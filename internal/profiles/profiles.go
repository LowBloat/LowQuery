// Package profiles keeps connection profiles in connections.json in the
// user's configuration folder. Passwords live in the OS credential store
// (Windows Credential Manager, Keychain, Secret Service), never in the file.
package profiles

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

const keyringService = "dev.lowbloat.lowquery"

type Store struct {
	path string
	mu   sync.Mutex
}

// ConfigDir is the folder with connections.json and the AI activity log, the
// same one the first releases used: %APPDATA%\LowBloat\LowQuery\config on
// Windows, ~/Library/Application Support/dev.LowBloat.LowQuery on macOS,
// ~/.config/lowquery on Linux.
func ConfigDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	switch {
	case filepath.Base(base) == "Application Support": // macOS
		return filepath.Join(base, "dev.LowBloat.LowQuery"), nil
	case os.PathSeparator == '\\': // Windows: %APPDATA%
		return filepath.Join(base, "LowBloat", "LowQuery", "config"), nil
	default:
		return filepath.Join(base, "lowquery"), nil
	}
}

// Dir is the folder the store keeps connections.json in.
func (s *Store) Dir() string { return filepath.Dir(s.path) }

func NewStore(configDir string) (*Store, error) {
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return nil, err
	}
	return &Store{path: filepath.Join(configDir, "connections.json")}, nil
}

func (s *Store) List() ([]model.ConnectionProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read()
}

func (s *Store) Get(id string) (model.ConnectionProfile, error) {
	all, err := s.List()
	if err != nil {
		return model.ConnectionProfile{}, err
	}
	for _, p := range all {
		if p.ID == id {
			return p, nil
		}
	}
	return model.ConnectionProfile{}, apperr.New(apperr.NotFound, "Connection not found.")
}

// Save creates or updates the profile. password: non-nil stores it (an empty
// string deletes it), nil keeps the current password.
func (s *Store) Save(profile model.ConnectionProfile, password *string) (model.ConnectionProfile, error) {
	if err := validate(&profile); err != nil {
		return profile, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.read()
	if err != nil {
		return profile, err
	}
	if profile.ID == "" {
		profile.ID = uuid.NewString()
	}
	found := false
	for i := range all {
		if all[i].ID == profile.ID {
			all[i] = profile
			found = true
			break
		}
	}
	if !found {
		all = append(all, profile)
	}
	if err := s.write(all); err != nil {
		return profile, err
	}

	switch {
	case !profile.SavePassword:
		err = deleteSecret(profile.ID)
	case password != nil && *password == "":
		err = deleteSecret(profile.ID)
	case password != nil:
		err = setSecret(profile.ID, *password)
	}
	if err != nil {
		return profile, storeError(err)
	}
	return profile, nil
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.read()
	if err != nil {
		return err
	}
	kept := all[:0]
	for _, p := range all {
		if p.ID != id {
			kept = append(kept, p)
		}
	}
	if err := s.write(kept); err != nil {
		return err
	}
	if err := deleteSecret(id); err != nil {
		return storeError(err)
	}
	return nil
}

func (s *Store) read() ([]model.ConnectionProfile, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return []model.ConnectionProfile{}, nil
	}
	if err != nil {
		return nil, apperr.Internalf("%v", err)
	}
	var all []model.ConnectionProfile
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, apperr.Internalf("%v", err)
	}
	if all == nil {
		all = []model.ConnectionProfile{}
	}
	return all, nil
}

// write goes to a temporary file that is then renamed, so the JSON is not
// corrupted if the process dies mid-write.
func (s *Store) write(all []model.ConnectionProfile) error {
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return apperr.Internalf("%v", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return apperr.Internalf("%v", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return apperr.Internalf("%v", err)
	}
	return nil
}

func validate(p *model.ConnectionProfile) error {
	if strings.TrimSpace(p.Name) == "" {
		return apperr.New(apperr.Invalid, "Enter a name for the connection.")
	}
	if p.Engine == model.Oracle {
		switch p.OracleConnectType {
		case model.OracleCustom:
			if strings.TrimSpace(p.ConnectString) == "" {
				return apperr.New(apperr.Invalid, "Enter the descriptor or Easy Connect string.")
			}
			return nil
		case model.OracleTNS:
			if strings.TrimSpace(p.TnsAlias) == "" {
				return apperr.New(apperr.Invalid, "Choose a TNS alias.")
			}
			return nil
		}
	}
	if p.Engine == model.SQLite {
		if strings.TrimSpace(p.Database) == "" {
			return apperr.New(apperr.Invalid, "Choose the database file.")
		}
		return nil
	}
	if strings.TrimSpace(p.Host) == "" {
		return apperr.New(apperr.Invalid, "Enter the host.")
	}
	return nil
}

// StoredPassword returns the password saved for a profile, if any.
func StoredPassword(id string) (*string, error) {
	if id == "" {
		return nil, nil
	}
	pw, ok, err := getSecret(id)
	if err != nil {
		return nil, storeError(err)
	}
	if !ok {
		return nil, nil
	}
	return &pw, nil
}

// RememberPassword stores a password typed at connect time when the profile
// keeps passwords.
func RememberPassword(id, password string) error {
	if id == "" || password == "" {
		return nil
	}
	if err := setSecret(id, password); err != nil {
		return storeError(err)
	}
	return nil
}

func storeError(err error) error {
	return apperr.Internalf("System credential store: %v", err)
}
