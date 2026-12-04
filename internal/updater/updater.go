// Package updater updates LowQuery from GitHub Releases with the same
// manifest (latest.json) and signatures as the Tauri updater, so Tauri
// installs and Go installs read one manifest and trust one key.
//
// The flow: FetchManifest, Manifest.Select for this platform, Download
// (which verifies the minisign signature against PublicKey), then Install
// and Relaunch. Detect tells whether this copy can install updates at all.
package updater

// PublicKey verifies every update: base64 of a minisign public key file, the
// value of plugins.updater.pubkey in src-tauri/tauri.conf.json. Changing it
// strands every install that trusts the old key.
const PublicKey = "dW50cnVzdGVkIGNvbW1lbnQ6IG1pbmlzaWduIHB1YmxpYyBrZXk6IEMzQjQyRUZERDRFNDI2QUIKUldTckp1VFUvUzYwdzYwaVpFS1dtRjhzeFZxbkt4VEpjMUorbEN2emk1MjdHektJczlTcXl4SkYK"

// ManifestURL is the manifest every release publishes.
const ManifestURL = "https://github.com/LowBloat/LowQuery/releases/latest/download/latest.json"

// ProgressEvent is the event download progress is sent as.
const ProgressEvent = "update-progress"
