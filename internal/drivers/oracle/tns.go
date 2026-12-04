package oracle

// Oracle network configuration: finds tnsnames.ora the way Oracle clients do
// and reads it without requiring UTF-8.
//
// Search order: TNS_ADMIN, ORACLE_HOME/network/admin, the Oracle homes
// registered in the Windows registry, Oracle clients and Instant Clients on
// the library path, then the system folders used on Linux and macOS.
//
// Corporate tnsnames.ora files are often saved as Latin-1 (accented
// comments). Aliases are resolved here and the driver receives the full
// descriptor.

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

const (
	tnsNames      = "tnsnames.ora"
	maxIfileDepth = 8
)

// TNSEntry is one alias of a tnsnames.ora.
type TNSEntry struct {
	Alias       string  `json:"alias"`
	Descriptor  string  `json:"descriptor"`
	Host        *string `json:"host"`
	Port        *uint16 `json:"port"`
	ServiceName *string `json:"serviceName"`
	SID         *string `json:"sid"`
	Protocol    *string `json:"protocol"`
}

// TNSSource is a folder with a tnsnames.ora, as shown in the "Oracle
// client" picker.
type TNSSource struct {
	Dir string `json:"dir"`
	// Oracle home name (OraClient19Home1) or the folder itself.
	Label string `json:"label"`
	// Where it was found: TNS_ADMIN, ORACLE_HOME, Windows registry...
	Origin  string     `json:"origin"`
	Entries []TNSEntry `json:"entries"`
	Error   *string    `json:"error"`
}

type tnsCandidate struct {
	dir, label, origin string
}

// TNSSources returns every folder with a tnsnames.ora found on this machine,
// in search order (the oracle_tns_sources command).
func TNSSources() []TNSSource {
	seen := map[string]bool{}
	out := []TNSSource{}
	for _, c := range tnsCandidates(envValue) {
		if !isFile(filepath.Join(c.dir, tnsNames)) {
			continue
		}
		key := pathKey(c.dir)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, readSource(c.dir, c.label, c.origin))
	}
	return out
}

// TNSFolder reads a folder picked by the user (the oracle_tns_folder
// command). Accepts the network/admin folder, an Oracle home or Instant
// Client folder, or the tnsnames.ora file.
func TNSFolder(path string) (*TNSSource, error) {
	dir, ok := normalizeDir(strings.TrimSpace(path))
	if !ok {
		return nil, apperr.NotFoundf("No %s found in %s.", tnsNames, path)
	}
	src := readSource(dir, dir, "Selected folder")
	return &src, nil
}

// ResolveTNS resolves an alias to its descriptor and the folder it came
// from. With configDir, only that folder is used; otherwise the discovered
// folders are searched in order.
func ResolveTNS(alias string, configDir string) (descriptor, dir string, err error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return "", "", apperr.Invalidf("Choose a TNS alias.")
	}
	var sources []TNSSource
	if strings.TrimSpace(configDir) != "" {
		src, err := TNSFolder(configDir)
		if err != nil {
			return "", "", err
		}
		sources = []TNSSource{*src}
	} else {
		sources = TNSSources()
	}
	if len(sources) == 0 {
		return "", "", apperr.Connectionf(
			"No %s found. Set TNS_ADMIN, install an Oracle client or choose the folder in the connection.", tnsNames)
	}
	for _, src := range sources {
		if e := findEntry(src.Entries, alias, defaultDomain(src.Dir)); e != nil {
			return e.Descriptor, src.Dir, nil
		}
	}
	searched := make([]string, len(sources))
	for i, src := range sources {
		searched[i] = filepath.Join(src.Dir, tnsNames)
	}
	return "", "", apperr.Connectionf("TNS alias \"%s\" was not found in %s.", alias, strings.Join(searched, ", "))
}

// defaultTNSDir is the first discovered folder, used for aliases typed in a
// custom connect string when the profile has no folder of its own.
func defaultTNSDir() string {
	if sources := TNSSources(); len(sources) > 0 {
		return sources[0].Dir
	}
	return ""
}

// findEntry matches aliases without case; NAMES.DEFAULT_DOMAIN from
// sqlnet.ora is appended when the bare name is not defined, as Oracle
// clients do.
func findEntry(entries []TNSEntry, alias, domain string) *TNSEntry {
	for i := range entries {
		if strings.EqualFold(entries[i].Alias, alias) {
			return &entries[i]
		}
	}
	if domain == "" || strings.Contains(alias, ".") {
		return nil
	}
	qualified := alias + "." + domain
	for i := range entries {
		if strings.EqualFold(entries[i].Alias, qualified) {
			return &entries[i]
		}
	}
	return nil
}

func defaultDomain(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "sqlnet.ora"))
	if err != nil {
		return ""
	}
	for _, p := range parseTNS(decodeText(data)) {
		for _, k := range p.keys {
			if strings.EqualFold(k, "names.default_domain") {
				return strings.TrimSpace(p.value)
			}
		}
	}
	return ""
}

func readSource(dir, label, origin string) TNSSource {
	var entries []TNSEntry
	src := TNSSource{Dir: dir, Label: label, Origin: origin, Entries: []TNSEntry{}}
	if err := readTNSFile(filepath.Join(dir, tnsNames), dir, &entries, map[string]bool{}, 0); err != nil {
		msg := err.Error()
		src.Error = &msg
	}
	// A later definition replaces an earlier one, keeping its position.
	index := map[string]int{}
	for _, e := range entries {
		key := strings.ToLower(e.Alias)
		if i, ok := index[key]; ok {
			src.Entries[i] = e
			continue
		}
		index[key] = len(src.Entries)
		src.Entries = append(src.Entries, e)
	}
	return src
}

type tnsError string

func (e tnsError) Error() string { return string(e) }

func readTNSFile(file, dir string, out *[]TNSEntry, visited map[string]bool, depth int) error {
	key := pathKey(file)
	if depth > maxIfileDepth || visited[key] {
		return tnsError("IFILE cycle or nesting too deep at " + file)
	}
	visited[key] = true
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	for _, p := range parseTNS(decodeText(data)) {
		if len(p.keys) == 1 && strings.EqualFold(p.keys[0], "ifile") {
			included := strings.Trim(strings.TrimSpace(p.value), `"`)
			if !filepath.IsAbs(included) {
				included = filepath.Join(dir, included)
			}
			if err := readTNSFile(included, dir, out, visited, depth+1); err != nil {
				return err
			}
			continue
		}
		for _, alias := range p.keys {
			*out = append(*out, tnsEntry(alias, p.value))
		}
	}
	return nil
}

func tnsEntry(alias, value string) TNSEntry {
	descriptor := strings.Join(strings.Fields(value), " ")
	e := TNSEntry{
		Alias:       alias,
		Descriptor:  descriptor,
		Host:        descriptorParam(descriptor, "HOST"),
		ServiceName: descriptorParam(descriptor, "SERVICE_NAME"),
		SID:         descriptorParam(descriptor, "SID"),
	}
	if p := descriptorParam(descriptor, "PORT"); p != nil {
		if n, err := strconv.ParseUint(*p, 10, 16); err == nil {
			port := uint16(n)
			e.Port = &port
		}
	}
	if p := descriptorParam(descriptor, "PROTOCOL"); p != nil {
		upper := strings.ToUpper(*p)
		e.Protocol = &upper
	}
	return e
}

// decodeText reads UTF-8 when valid, otherwise Latin-1 (every byte is a code
// point).
func decodeText(data []byte) string {
	data = []byte(strings.TrimPrefix(string(data), "\xEF\xBB\xBF"))
	if utf8.Valid(data) {
		return string(data)
	}
	runes := make([]rune, len(data))
	for i, b := range data {
		runes[i] = rune(b)
	}
	return string(runes)
}

// descriptorParam returns the first (KEY = value) in a descriptor, without
// case.
func descriptorParam(descriptor, key string) *string {
	i := 0
	for {
		off := strings.IndexByte(descriptor[i:], '(')
		if off < 0 {
			return nil
		}
		j := i + off + 1
		for j < len(descriptor) && isASCIISpace(descriptor[j]) {
			j++
		}
		end := j + len(key)
		if end <= len(descriptor) && strings.EqualFold(descriptor[j:end], key) {
			k := end
			for k < len(descriptor) && isASCIISpace(descriptor[k]) {
				k++
			}
			if k < len(descriptor) && descriptor[k] == '=' {
				rest := descriptor[k+1:]
				if p := strings.IndexByte(rest, ')'); p >= 0 {
					rest = rest[:p]
				}
				value := strings.TrimSpace(rest)
				if value != "" && !strings.HasPrefix(value, "(") {
					return &value
				}
			}
		}
		i = i + off + 1
	}
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

type tnsPair struct {
	keys  []string
	value string
}

// parseTNS reads `name[, name...] = value` entries. A value starting with
// `(` runs until its parentheses balance; any other value ends at the line
// break. `#` starts a comment.
func parseTNS(text string) []tnsPair {
	chars := []rune(text)
	n := len(chars)
	i := 0
	var out []tnsPair
	skipComment := func() {
		for i < n && chars[i] != '\n' {
			i++
		}
	}
	for {
		// Whitespace and comments before the names.
		for i < n && (unicode.IsSpace(chars[i]) || chars[i] == '#') {
			if chars[i] == '#' {
				skipComment()
			} else {
				i++
			}
		}
		if i >= n {
			break
		}

		// Names up to '='.
		var names strings.Builder
		malformed := false
		for i < n && chars[i] != '=' {
			switch chars[i] {
			case '#':
				skipComment()
			case '(', ')':
				malformed = true
				i++
			default:
				names.WriteRune(chars[i])
				i++
			}
		}
		if i >= n {
			break
		}
		i++ // '='

		// Value.
		for i < n && unicode.IsSpace(chars[i]) {
			i++
		}
		var value strings.Builder
		if i < n && chars[i] == '(' {
			depth := 0
			for i < n {
				c := chars[i]
				if c == '#' {
					skipComment()
					continue
				}
				value.WriteRune(c)
				i++
				if c == '(' {
					depth++
				} else if c == ')' {
					if depth > 0 {
						depth--
					}
					if depth == 0 {
						break
					}
				}
			}
		} else {
			for i < n && chars[i] != '\n' && chars[i] != '#' {
				value.WriteRune(chars[i])
				i++
			}
		}

		if malformed {
			continue
		}
		// Each name is the last word before a comma; stray text before it (an
		// unterminated line) is ignored.
		var keys []string
		for _, part := range strings.Split(names.String(), ",") {
			if words := strings.Fields(part); len(words) > 0 {
				keys = append(keys, words[len(words)-1])
			}
		}
		v := strings.TrimSpace(value.String())
		if len(keys) > 0 && v != "" {
			out = append(out, tnsPair{keys: keys, value: v})
		}
	}
	return out
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func pathKey(path string) string {
	p := path
	if abs, err := filepath.Abs(path); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

// normalizeDir returns the folder holding tnsnames.ora: the folder itself,
// its network/admin (Oracle home or Instant Client folder) or the parent of
// the file.
func normalizeDir(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	if isFile(path) {
		return filepath.Dir(path), true
	}
	for _, d := range []string{path, filepath.Join(path, "network", "admin")} {
		if isFile(filepath.Join(d, tnsNames)) {
			return d, true
		}
	}
	return "", false
}

func clientLibraryIn(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if name == "oci.dll" || strings.HasPrefix(name, "libclntsh.so") ||
			(strings.HasPrefix(name, "libclntsh.") && strings.HasSuffix(name, ".dylib")) {
			return true
		}
	}
	return false
}

// envValue is an environment variable, empty when unset or blank.
func envValue(name string) string {
	v := os.Getenv(name)
	if strings.TrimSpace(v) == "" {
		return ""
	}
	return v
}

func tnsCandidates(env func(string) string) []tnsCandidate {
	var out []tnsCandidate
	push := func(dir, label, origin string) {
		out = append(out, tnsCandidate{dir: dir, label: label, origin: origin})
	}
	if dir := strings.TrimSpace(env("TNS_ADMIN")); dir != "" {
		push(dir, dir, "TNS_ADMIN")
	}
	if home := strings.TrimSpace(env("ORACLE_HOME")); home != "" {
		push(filepath.Join(home, "network", "admin"), home, "ORACLE_HOME")
	}
	for _, h := range registryHomes() {
		push(h.dir, h.label, h.origin)
	}

	libVars := []string{"PATH"}
	if runtime.GOOS != "windows" {
		libVars = append(libVars, "LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH")
	}
	for _, name := range libVars {
		value := env(name)
		if value == "" {
			continue
		}
		for _, dir := range filepath.SplitList(value) {
			if dir == "" || !clientLibraryIn(dir) {
				continue
			}
			// Instant Client keeps network/admin next to the library; a full
			// client has it next to its bin folder.
			push(filepath.Join(dir, "network", "admin"), dir, "Instant Client on PATH")
			if home := filepath.Dir(filepath.Clean(dir)); home != filepath.Clean(dir) {
				push(filepath.Join(home, "network", "admin"), home, "Oracle client on PATH")
			}
		}
	}

	if runtime.GOOS != "windows" {
		for _, dir := range []string{"/etc", "/var/opt/oracle"} {
			push(dir, dir, "System folder")
		}
	}
	return out
}
