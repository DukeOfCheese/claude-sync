package sync

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tawanorg/claude-sync/internal/config"
)

// storeKeys lists what is currently in the bucket, for failure messages.
func storeKeys(m *mockStorage) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func hasObject(m *mockStorage, key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok
}

// backdate ages a file so Pull sees the remote copy as newer. Pull skips a
// local file whose mtime is ahead of the remote object's.
func backdate(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("failed to backdate %s: %v", path, err)
	}
}

// freshState returns state for a device that has never synced.
func freshState(t *testing.T) *SyncState {
	t.Helper()
	state, err := LoadStateFromDir(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create state: %v", err)
	}
	return state
}

func TestExtractPlatformKeys(t *testing.T) {
	settings := []byte(`{
	  "model": "opus",
	  "statusLine": {"type": "command", "command": "node ${HOME}/line.mjs"},
	  "env": {"FOO": "bar"}
	}`)

	overlay, err := ExtractPlatformKeys(settings, DefaultPlatformKeys)
	if err != nil {
		t.Fatal(err)
	}

	obj, ok := parseJSONObject(overlay)
	if !ok {
		t.Fatalf("overlay is not a JSON object: %s", overlay)
	}
	if _, present := obj["statusLine"]; !present {
		t.Error("statusLine missing from overlay")
	}
	if _, present := obj["env"]; !present {
		t.Error("env missing from overlay")
	}
	if _, present := obj["model"]; present {
		t.Error("model is portable and must stay out of the per-OS overlay")
	}
}

func TestExtractPlatformKeysNonePresent(t *testing.T) {
	overlay, err := ExtractPlatformKeys([]byte(`{"model":"opus"}`), DefaultPlatformKeys)
	if err != nil {
		t.Fatal(err)
	}
	if overlay != nil {
		t.Fatalf("expected no overlay when no per-OS keys are set, got %s", overlay)
	}
}

func TestExtractPlatformKeysMalformedJSON(t *testing.T) {
	// settings.json is synced as an opaque file; a user with a broken one
	// should still get plain whole-file behavior rather than a failed push.
	overlay, err := ExtractPlatformKeys([]byte(`{not json`), DefaultPlatformKeys)
	if err != nil {
		t.Fatalf("malformed settings must not error: %v", err)
	}
	if overlay != nil {
		t.Fatalf("expected no overlay for malformed settings, got %s", overlay)
	}
}

// The overlay for this OS beats whatever the shared document happens to carry,
// which is the whole point: another platform's statusLine must not land here.
func TestMergePlatformSettingsOverlayWins(t *testing.T) {
	shared := []byte(`{"model":"opus","statusLine":{"command":"mac-line"}}`)
	overlay := []byte(`{"statusLine":{"command":"win-line"}}`)

	merged, err := MergePlatformSettings(shared, overlay, nil, DefaultPlatformKeys)
	if err != nil {
		t.Fatal(err)
	}

	obj, _ := parseJSONObject(merged)
	if got := string(obj["statusLine"]); !strings.Contains(got, "win-line") {
		t.Errorf("statusLine = %s, want the overlay's win-line", got)
	}
	if got := string(obj["model"]); got != `"opus"` {
		t.Errorf("portable key model = %s, want it to converge from shared", got)
	}
}

// A device that has never pushed has no overlay yet. Its working statusLine
// must survive the first pull instead of being replaced by another OS's value.
func TestMergePlatformSettingsFallsBackToLocal(t *testing.T) {
	shared := []byte(`{"model":"opus","statusLine":{"command":"mac-line"}}`)
	local := []byte(`{"statusLine":{"command":"local-line"}}`)

	merged, err := MergePlatformSettings(shared, nil, local, DefaultPlatformKeys)
	if err != nil {
		t.Fatal(err)
	}

	obj, _ := parseJSONObject(merged)
	if got := string(obj["statusLine"]); !strings.Contains(got, "local-line") {
		t.Errorf("statusLine = %s, want the local value preserved", got)
	}
}

// With no per-OS value anywhere, the shared document's copy is dropped rather
// than adopted, so one platform's value cannot leak onto another.
func TestMergePlatformSettingsDropsUnbackedKey(t *testing.T) {
	shared := []byte(`{"model":"opus","statusLine":{"command":"mac-line"}}`)

	merged, err := MergePlatformSettings(shared, nil, nil, DefaultPlatformKeys)
	if err != nil {
		t.Fatal(err)
	}

	obj, _ := parseJSONObject(merged)
	if _, present := obj["statusLine"]; present {
		t.Errorf("statusLine should be dropped, got %s", merged)
	}
	if got := string(obj["model"]); got != `"opus"` {
		t.Errorf("model = %s, want it kept", got)
	}
}

// A no-op merge must return the shared bytes untouched. Re-marshalling would
// sort the user's keys and churn the file hash on every single pull.
func TestMergePlatformSettingsNoOpIsByteStable(t *testing.T) {
	shared := []byte(`{"zeta":1,"alpha":2,"statusLine":{"command":"x"}}`)
	overlay := []byte(`{"statusLine":{"command":"x"}}`)

	merged, err := MergePlatformSettings(shared, overlay, nil, DefaultPlatformKeys)
	if err != nil {
		t.Fatal(err)
	}
	if string(merged) != string(shared) {
		t.Errorf("no-op merge rewrote the file:\n got %s\nwant %s", merged, shared)
	}
}

func TestMergePlatformSettingsMalformedSharedPassesThrough(t *testing.T) {
	shared := []byte(`{not json`)
	merged, err := MergePlatformSettings(shared, nil, nil, DefaultPlatformKeys)
	if err != nil {
		t.Fatal(err)
	}
	if string(merged) != string(shared) {
		t.Errorf("malformed shared document should pass through unchanged, got %s", merged)
	}
}

func TestPlatformRemoteKeyIsNamespaced(t *testing.T) {
	key := PlatformRemoteKey("windows", "settings.json")
	if key != "_external/platform/windows/settings.json.age" {
		t.Errorf("PlatformRemoteKey = %q", key)
	}
	if !IsPlatformKey(key) {
		t.Error("overlay key must be recognized as platform-namespaced")
	}
	if IsPlatformKey("settings.json.age") {
		t.Error("a regular key must not be treated as an overlay")
	}
}

// Conflict copies are written raw: merging into settings.json.conflict.<ts>
// would defeat the point of preserving the remote side verbatim.
func TestIsPlatformSplitPathExactMatchOnly(t *testing.T) {
	if !IsPlatformSplitPath("settings.json") {
		t.Error("settings.json should be split")
	}
	if IsPlatformSplitPath("settings.json.conflict.20260610-120000") {
		t.Error("conflict copies must not be merged")
	}
	if IsPlatformSplitPath("projects/x/settings.json") {
		t.Error("only the root settings files are split")
	}
}

// TestCrossPlatformSettingsOverlay is the end-to-end case behind this feature:
// a Mac and a Windows device share one bucket, and each keeps its own
// statusLine while portable keys still converge between them.
func TestCrossPlatformSettingsOverlay(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)

	mac := env.syncer
	mac.platformOverride = "darwin"

	// The Mac configures a statusline pointing at a macOS-only script.
	writeFile(t, env.claudeDir, "settings.json",
		`{"model":"opus","statusLine":{"command":"node /Users/sjs/tools/line.mjs"}}`)
	if _, err := mac.Push(ctx); err != nil {
		t.Fatalf("mac push: %v", err)
	}

	if !hasObject(env.store, "_external/platform/darwin/settings.json.age") {
		t.Fatalf("no darwin overlay written; keys: %v", storeKeys(env.store))
	}
	if !hasObject(env.store, "settings.json.age") {
		t.Error("shared settings object must still be written for older clients")
	}

	// A Windows device joins the same bucket with its own statusline already
	// configured locally, and has never pushed.
	win := &Syncer{
		storage:          env.store,
		encryptor:        mac.encryptor,
		state:            freshState(t),
		claudeDir:        t.TempDir(),
		quiet:            true,
		cfg:              &config.Config{},
		platformOverride: "windows",
	}
	writeFile(t, win.claudeDir, "settings.json",
		`{"statusLine":{"command":"node C:/Users/bob/tools/line.mjs"}}`)
	// Its statusline was configured before the Mac ever pushed, so the remote
	// is newer and Pull will actually fetch it.
	backdate(t, filepath.Join(win.claudeDir, "settings.json"))

	if _, err := win.Pull(ctx); err != nil {
		t.Fatalf("windows pull: %v", err)
	}

	got := readFile(t, win.claudeDir, "settings.json")
	if strings.Contains(got, "/Users/sjs/tools/line.mjs") {
		t.Errorf("macOS statusline leaked onto Windows:\n%s", got)
	}
	if !strings.Contains(got, "C:/Users/bob/tools/line.mjs") {
		t.Errorf("Windows statusline was not preserved:\n%s", got)
	}
	if !strings.Contains(got, `"opus"`) {
		t.Errorf("portable key did not converge:\n%s", got)
	}

	// Now Windows pushes, publishing its own overlay. The Mac must keep its own.
	if _, err := win.Push(ctx); err != nil {
		t.Fatalf("windows push: %v", err)
	}
	if !hasObject(env.store, "_external/platform/windows/settings.json.age") {
		t.Fatalf("no windows overlay written; keys: %v", storeKeys(env.store))
	}

	mac.state = freshState(t)
	if _, err := mac.Pull(ctx); err != nil {
		t.Fatalf("mac re-pull: %v", err)
	}
	macGot := readFile(t, env.claudeDir, "settings.json")
	if !strings.Contains(macGot, "/Users/sjs/tools/line.mjs") {
		t.Errorf("Mac lost its own statusline after Windows pushed:\n%s", macGot)
	}
	if strings.Contains(macGot, "C:/Users/bob") {
		t.Errorf("Windows statusline leaked onto the Mac:\n%s", macGot)
	}
}

func TestPlatformSyncCanBeDisabled(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	env.syncer.cfg.SetPlatformSync(false)

	writeFile(t, env.claudeDir, "settings.json", `{"statusLine":{"command":"x"}}`)
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatal(err)
	}

	for _, key := range storeKeys(env.store) {
		if IsPlatformKey(key) {
			t.Errorf("overlay %q written while platform_sync is disabled", key)
		}
	}
}

func TestPlatformKeysConfigurable(t *testing.T) {
	env := setupTestEnv(t)
	env.syncer.cfg.PlatformKeys = []string{"hooks"}

	keys := env.syncer.platformKeys()
	if len(keys) != 1 || keys[0] != "hooks" {
		t.Fatalf("platformKeys() = %v, want the configured override", keys)
	}

	overlay, err := ExtractPlatformKeys(
		[]byte(`{"hooks":{"Stop":[]},"statusLine":{"command":"x"}}`), keys)
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := parseJSONObject(overlay)
	if _, present := obj["hooks"]; !present {
		t.Error("configured key hooks missing from overlay")
	}
	if _, present := obj["statusLine"]; present {
		t.Error("statusLine should not be per-OS once the default set is overridden")
	}
}

// Upgrading grows the built-in exclude list, which turns previously synced
// files into "deletions". Acting on those would wipe objects out of the bucket
// as a side effect of installing a new version, so they are held back.
func TestPushHoldsBackDefaultExcludeDeletions(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)

	// Simulate a file synced before the exclude existed: present in state and
	// in the bucket, but no longer picked up by the local scan.
	writeFile(t, env.claudeDir, "projects/.DS_Store", "junk")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if hasObject(env.store, "projects/.DS_Store.age") {
		t.Fatal("a default-excluded file should never be uploaded in the first place")
	}

	// Put it in state directly, as an older version would have left it.
	info, err := os.Stat(filepath.Join(env.claudeDir, "projects/.DS_Store"))
	if err != nil {
		t.Fatal(err)
	}
	env.syncer.state.UpdateFile("projects/.DS_Store", info, "stale-hash")
	if err := env.store.Upload(ctx, "projects/.DS_Store.age", []byte("old")); err != nil {
		t.Fatal(err)
	}

	result, err := env.syncer.Push(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.SkippedDeletes) != 1 || result.SkippedDeletes[0] != "projects/.DS_Store" {
		t.Errorf("SkippedDeletes = %v, want the newly excluded file", result.SkippedDeletes)
	}
	if !hasObject(env.store, "projects/.DS_Store.age") {
		t.Error("remote object was deleted without the user asking for a prune")
	}

	// With --prune the user has asked, so it goes.
	env.syncer.PruneDefaultExcluded = true
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if hasObject(env.store, "projects/.DS_Store.age") {
		t.Error("--prune should have removed the remote object")
	}
}

// Older buckets hold a complete settings.json and no overlay at all. Pulling
// one must produce that whole document, not a stripped-down version.
func TestPullWithoutOverlayKeepsSharedDocument(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)

	writeFile(t, env.claudeDir, "settings.json", `{"model":"opus","permissions":{"defaultMode":"auto"}}`)
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatal(err)
	}

	fresh := &Syncer{
		storage:   env.store,
		encryptor: env.syncer.encryptor,
		state:     freshState(t),
		claudeDir: t.TempDir(),
		quiet:     true,
		cfg:       &config.Config{},
	}
	if _, err := fresh.Pull(ctx); err != nil {
		t.Fatal(err)
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readFile(t, fresh.claudeDir, "settings.json")), &obj); err != nil {
		t.Fatalf("pulled settings.json is not valid JSON: %v", err)
	}
	if _, present := obj["permissions"]; !present {
		t.Error("permissions key lost on a pull with no overlay present")
	}
}
