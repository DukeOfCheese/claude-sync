package sync

import (
	"encoding/json"
	"runtime"
	"strings"
)

// Per-OS settings overlay.
//
// Some settings.json keys name things that only exist on one operating system:
// a statusLine command pointing at a script outside ~/.claude, an env var
// holding a POSIX path, an apiKeyHelper shell invocation. Syncing those keys
// verbatim means the last device to push wins and every other OS gets a broken
// value — the macOS statusline command lands on Windows, where the script it
// names does not exist.
//
// So those keys are additionally written to a per-OS object, and a pull prefers
// this OS's copy. Two Macs still converge with each other; a Mac and a Windows
// box no longer overwrite one another.
//
// The overlay is purely additive: the shared object stays a complete
// settings.json, byte-identical to what earlier versions wrote. An older binary
// pulling after a newer binary pushed still gets a whole file, so there is no
// wire-format break and no migration step.

// PlatformPrefix namespaces per-OS objects in the bucket.
//
// It nests under _external/ deliberately. That prefix is not a
// ~/.claude-relative path and is already filtered out of the regular pull by
// every released version, so an un-upgraded client ignores these objects
// instead of downloading them into a junk ~/.claude/_platform/ directory.
const PlatformPrefix = "_external/platform/"

// PlatformSplitPaths are the files that carry a per-OS overlay.
var PlatformSplitPaths = []string{
	"settings.json",
	"settings.local.json",
}

// DefaultPlatformKeys are the settings.json keys treated as per-OS.
//
// hooks is deliberately absent. claude-sync's own auto-sync hooks are bare
// command names ("claude-sync pull -q") that work anywhere, and users expect
// hook changes to propagate. Anyone with OS-specific hooks can add "hooks" via
// the platform_keys config option.
var DefaultPlatformKeys = []string{
	"statusLine",
	"env",
	"apiKeyHelper",
	"awsAuthRefresh",
}

// PlatformKey returns the OS family this device belongs to. Architecture is
// deliberately excluded: an arm64 and an amd64 Mac have the same filesystem
// layout and should share an overlay.
func PlatformKey() string {
	return runtime.GOOS
}

// platformKeyName is the OS family this syncer publishes under. Tests set
// platformOverride to stand in for a device running a different OS, which is
// the only way to exercise the cross-OS path from a single test binary.
func (s *Syncer) platformKeyName() string {
	if s.platformOverride != "" {
		return s.platformOverride
	}
	return PlatformKey()
}

// IsPlatformSplitPath reports whether relPath carries a per-OS overlay.
// The match is exact, so conflict copies (settings.json.conflict.<ts>) are
// written through raw rather than merged.
func IsPlatformSplitPath(relPath string) bool {
	for _, p := range PlatformSplitPaths {
		if relPath == p {
			return true
		}
	}
	return false
}

// PlatformRemoteKey returns the remote key holding platformKey's overlay for
// relPath, e.g. _external/platform/windows/settings.json.age.
func PlatformRemoteKey(platformKey, relPath string) string {
	return PlatformPrefix + platformKey + "/" + relPath + ".age"
}

// IsPlatformKey reports whether a remote key belongs to the overlay namespace.
func IsPlatformKey(remoteKey string) bool {
	return strings.HasPrefix(remoteKey, PlatformPrefix)
}

// ExtractPlatformKeys returns just the per-OS keys from a settings document,
// as a JSON object ready to upload. It returns nil when the document holds
// none of them, so no empty overlay is written.
//
// Invalid JSON is not an error: settings.json is synced as an opaque file and a
// user with a malformed one should still get plain whole-file behavior.
func ExtractPlatformKeys(data []byte, keys []string) ([]byte, error) {
	raw, ok := parseJSONObject(data)
	if !ok {
		return nil, nil
	}

	overlay := make(map[string]json.RawMessage, len(keys))
	for _, k := range keys {
		if v, present := raw[k]; present {
			overlay[k] = v
		}
	}
	if len(overlay) == 0 {
		return nil, nil
	}
	return json.MarshalIndent(overlay, "", "  ")
}

// MergePlatformSettings combines the shared document with this device's
// overlay, resolving each per-OS key in priority order:
//
//	remote overlay for this OS  ->  the value already on disk  ->  absent
//
// Falling back to the local value matters on a device that has never pushed:
// its statusline survives the first pull instead of being replaced by whatever
// another OS happened to upload into the shared document.
//
// shared is returned unchanged when nothing needs rewriting, which keeps the
// common case byte-for-byte stable — json.MarshalIndent would otherwise reorder
// the user's keys on every pull and churn the file hash.
func MergePlatformSettings(shared, overlay, local []byte, keys []string) ([]byte, error) {
	sharedObj, ok := parseJSONObject(shared)
	if !ok {
		return shared, nil
	}

	overlayObj, _ := parseJSONObject(overlay)
	localObj, _ := parseJSONObject(local)

	changed := false
	for _, k := range keys {
		var want json.RawMessage
		var have bool

		if v, present := overlayObj[k]; present {
			want, have = v, true
		} else if v, present := localObj[k]; present {
			want, have = v, true
		}

		if !have {
			// No per-OS value anywhere. Drop the shared document's copy so one
			// OS's value cannot leak onto another through the shared object.
			if _, present := sharedObj[k]; present {
				delete(sharedObj, k)
				changed = true
			}
			continue
		}

		if cur, present := sharedObj[k]; !present || !jsonEqual(cur, want) {
			sharedObj[k] = want
			changed = true
		}
	}

	if !changed {
		return shared, nil
	}

	out, err := json.MarshalIndent(sharedObj, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// parseJSONObject decodes data as a JSON object, preserving each value's raw
// bytes so unknown keys survive a round trip. ok is false for empty input or
// anything that is not an object.
func parseJSONObject(data []byte) (map[string]json.RawMessage, bool) {
	if len(data) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

// jsonEqual compares two raw values by their canonical form, so a difference in
// whitespace alone does not count as a change.
func jsonEqual(a, b json.RawMessage) bool {
	return mcpServerEqual(a, b)
}
