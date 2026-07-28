package sync

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// PathMapper translates machine-specific project paths to portable tokens on
// push and back to local paths on pull, so sessions started on one device are
// resumable on another even when home directories or project layouts differ.
//
// Claude Code stores sessions under ~/.claude/projects/<encoded-cwd>/ where
// <encoded-cwd> is the working directory with every non-alphanumeric character
// replaced by "-" (e.g. /Users/alice/my-app -> -Users-alice-my-app). Because
// the encoding is keyed to the absolute path, a transcript synced verbatim to
// a machine with a different username or layout lands in a directory that
// `claude --resume` never looks at.
//
// The mapper rewrites two things:
//   - remote keys:   projects/-Users-alice-my-app/... -> projects/${HOME}-my-app/...
//   - file content:  /Users/alice -> ${HOME} (cwd fields, tool paths)
//
// HOME is always mapped. Additional prefixes (e.g. ~/work on one machine,
// ~/Projects on another) can be mapped via the path_map config, with both
// machines pointing their own local path at the same token name.
type PathMapper struct {
	// mappings ordered longest local path first so the most specific prefix wins
	mappings []pathMapping
}

type pathMapping struct {
	name       string // token name, e.g. "HOME", "WORK"
	localPath  string // absolute local path, no trailing separator
	slashLocal string // localPath with forward slashes, written back on resolve
	encLocal   string // localPath in Claude Code's directory encoding
	normRe     *regexp.Regexp
}

var pathTokenNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// windowsDriveRe matches a path that starts with a drive letter, e.g. C:\Users.
var windowsDriveRe = regexp.MustCompile(`^[A-Za-z]:`)

// sepClass matches one path separator in any flavour the same path can wear:
// "/" on Unix, "\" on Windows, and "\\" for a Windows path that has been
// escaped into a JSON string.
const sepClass = `[/\\]{1,2}`

// segClass matches one path segment: anything that is not a separator, quote,
// whitespace, or shell metacharacter. Excluding separators keeps the segment
// from swallowing the "\\" that delimits the next one.
const segClass = `[^\s"'<>|*?/\\]+`

// contentPathRe builds the regex used to find localPath inside file content.
// It matches the path written with any separator flavour, captures the path
// tail that follows it, and captures a trailing boundary character so
// "/Users/merv" can never match inside "/Users/mervynlally".
//
// Submatch layout: 1 = path tail, 2 = boundary.
func contentPathRe(localPath string) *regexp.Regexp {
	segments := regexp.MustCompile(`[/\\]`).Split(localPath, -1)
	quoted := make([]string, len(segments))
	for i, seg := range segments {
		quoted[i] = regexp.QuoteMeta(seg)
	}
	prefix := strings.Join(quoted, sepClass)

	pattern := prefix + `((?:` + sepClass + segClass + `)*)([^A-Za-z0-9_.-]|$)`
	if windowsDriveRe.MatchString(localPath) {
		// NTFS is case-insensitive, so the same path shows up as both
		// C:\Users\bob and c:\users\bob in real transcripts.
		pattern = `(?i)` + pattern
	}
	return regexp.MustCompile(pattern)
}

// toSlashBytes rewrites both escaped and bare backslashes to forward slashes.
// The doubled form has to go first or each half would become its own slash.
func toSlashBytes(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte(`\\`), []byte("/"))
	return bytes.ReplaceAll(b, []byte(`\`), []byte("/"))
}

// NewPathMapper builds a mapper for this device. userMap maps local absolute
// paths (already ~-expanded) to token names shared across devices.
func NewPathMapper(homeDir string, userMap map[string]string) (*PathMapper, error) {
	m := &PathMapper{}

	add := func(name, localPath string) error {
		// Trim either separator: a Windows home arrives as C:\Users\bob.
		localPath = strings.TrimRight(localPath, `/\`)
		if localPath == "" {
			return nil
		}
		if !pathTokenNameRe.MatchString(name) {
			return fmt.Errorf("invalid path_map token %q: use uppercase letters, digits, underscores (e.g. WORK)", name)
		}
		m.mappings = append(m.mappings, pathMapping{
			name:      name,
			localPath: localPath,
			// Not filepath.ToSlash: that is a no-op unless the process itself
			// is running on Windows, and a mapping for a Windows path can be
			// built anywhere (path_map, tests). Convert unconditionally.
			slashLocal: strings.ReplaceAll(localPath, `\`, "/"),
			encLocal:   EncodeClaudePath(localPath),
			normRe:     contentPathRe(localPath),
		})
		return nil
	}

	for localPath, name := range userMap {
		if strings.EqualFold(name, "HOME") {
			return nil, fmt.Errorf("path_map token HOME is reserved (the home directory is mapped automatically)")
		}
		if err := add(name, localPath); err != nil {
			return nil, err
		}
	}
	if homeDir != "" {
		if err := add("HOME", homeDir); err != nil {
			return nil, err
		}
	}

	// Longest local path first so ~/work maps to its own token before ~ does.
	sort.SliceStable(m.mappings, func(i, j int) bool {
		return len(m.mappings[i].localPath) > len(m.mappings[j].localPath)
	})

	return m, nil
}

// EncodeClaudePath applies Claude Code's project directory encoding: every
// character outside [A-Za-z0-9] becomes "-".
func EncodeClaudePath(p string) string {
	var b strings.Builder
	b.Grow(len(p))
	for _, r := range p {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// Tokens use the ${NAME} form in both remote keys and file content. This
// matches the format already written to existing buckets; note that a literal
// "${HOME}" in transcript content (e.g. a quoted shell snippet) is therefore
// indistinguishable from a normalized path and resolves to the local home
// directory on pull.
func pathToken(name string) string { return "${" + name + "}" }

const tokenPrefix = "${"

// splitProjectsPath splits "projects/<seg>/rest" into seg and "/rest".
// ok is false for paths not under projects/.
func splitProjectsPath(relPath string) (seg, rest string, ok bool) {
	const prefix = "projects/"
	if !strings.HasPrefix(relPath, prefix) {
		return "", "", false
	}
	remainder := relPath[len(prefix):]
	if i := strings.IndexByte(remainder, '/'); i >= 0 {
		return remainder[:i], remainder[i:], true
	}
	return remainder, "", true
}

// NormalizeRelPath rewrites a local relative path to its portable remote form.
// Only project directory segments are affected; everything else is unchanged.
// A nil mapper performs no translation (legacy behavior).
func (m *PathMapper) NormalizeRelPath(relPath string) string {
	if m == nil {
		return relPath
	}
	seg, rest, ok := splitProjectsPath(relPath)
	if !ok || strings.HasPrefix(seg, tokenPrefix) {
		return relPath
	}
	for _, mp := range m.mappings {
		if seg == mp.encLocal || strings.HasPrefix(seg, mp.encLocal+"-") {
			return "projects/" + pathToken(mp.name) + seg[len(mp.encLocal):] + rest
		}
	}
	return relPath
}

// ResolveRelPath rewrites a portable remote path back to a local relative
// path. ok is false when the path uses a token this device has no mapping
// for (the caller should skip the file and tell the user to extend path_map).
func (m *PathMapper) ResolveRelPath(relPath string) (string, bool) {
	if m == nil {
		return relPath, true
	}
	seg, rest, isProject := splitProjectsPath(relPath)
	if !isProject || !strings.HasPrefix(seg, tokenPrefix) {
		return relPath, true
	}
	for _, mp := range m.mappings {
		token := pathToken(mp.name)
		if strings.HasPrefix(seg, token) {
			return "projects/" + mp.encLocal + seg[len(token):] + rest, true
		}
	}
	return relPath, false
}

// NormalizeContent replaces this device's mapped path prefixes with portable
// tokens in file content. Replacement is boundary-aware so one user's home
// path never matches inside a longer username, and the path tail that follows
// the prefix is forward-slashed so a Windows path and a Unix path normalize to
// byte-identical remote content.
func (m *PathMapper) NormalizeContent(data []byte) []byte {
	if m == nil {
		return data
	}
	for i := range m.mappings {
		data = m.mappings[i].normalize(data)
	}
	return data
}

// normalize rewrites every occurrence of this mapping's local path to its
// token. The regex captures the trailing path tail (submatch 1) and the
// boundary character that ends it (submatch 2); only the tail is slash-
// normalized, so surrounding content is passed through untouched.
func (mp *pathMapping) normalize(data []byte) []byte {
	matches := mp.normRe.FindAllSubmatchIndex(data, -1)
	if matches == nil {
		return data
	}

	token := []byte(pathToken(mp.name))
	out := make([]byte, 0, len(data))
	last := 0
	for _, idx := range matches {
		out = append(out, data[last:idx[0]]...)
		out = append(out, token...)
		if idx[2] >= 0 {
			out = append(out, toSlashBytes(data[idx[2]:idx[3]])...)
		}
		if idx[4] >= 0 {
			out = append(out, data[idx[4]:idx[5]]...)
		}
		last = idx[1]
	}
	return append(out, data[last:]...)
}

// ResolveContent replaces portable tokens with this device's local paths.
//
// The local path is written with forward slashes even on Windows. Every Win32
// file API, and every runtime Claude Code shells out to, accepts "C:/Users/bob";
// substituting the native "C:\Users\bob" instead would emit a raw backslash into
// JSON string bodies, where "\U" is an illegal escape and would leave the file
// unparseable. cmd.exe builtins are the one consumer that needs backslashes.
func (m *PathMapper) ResolveContent(data []byte) []byte {
	if m == nil {
		return data
	}
	for _, mp := range m.mappings {
		data = bytes.ReplaceAll(data, []byte(pathToken(mp.name)), []byte(mp.slashLocal))
	}
	return data
}

// portableRootFiles are the top-level files whose content carries absolute
// paths: settings point at statusline scripts and hook commands, CLAUDE.md at
// project directories, history.jsonl at every cwd the user has typed in.
var portableRootFiles = map[string]bool{
	"history.jsonl":       true,
	"settings.json":       true,
	"settings.local.json": true,
	"CLAUDE.md":           true,
}

// portableDirs are the directories whose text content is translated.
//
// plugins/ is deliberately absent: it is a vendored third-party tree (tens of
// thousands of files) where rewriting content would be both slow and wrong.
var portableDirs = []string{
	"projects/",
	"agents/",
	"commands/",
	"skills/",
	"rules/",
	"workflows/",
	"plans/",
	"tasks/",
}

// portableExts are the text formats safe to rewrite. Scripts (.sh, .py, .mjs)
// are excluded on purpose — their paths are normally repo-relative, and a bad
// rewrite there breaks execution rather than just a stale reference.
var portableExts = map[string]bool{
	".jsonl": true,
	".json":  true,
	".md":    true,
	".txt":   true,
	".yaml":  true,
	".yml":   true,
	".toml":  true,
}

// IsPortableContentPath reports whether content path translation applies to
// this relative path: the machine-specific root files plus text formats under
// the portable directories. Conflict copies (path.conflict.<timestamp>)
// inherit the base path's rule.
func IsPortableContentPath(relPath string) bool {
	if i := strings.Index(relPath, ".conflict."); i >= 0 {
		relPath = relPath[:i]
	}
	if portableRootFiles[relPath] {
		return true
	}
	if !portableExts[path.Ext(relPath)] {
		return false
	}
	for _, dir := range portableDirs {
		if strings.HasPrefix(relPath, dir) {
			return true
		}
	}
	return false
}
