package sandbox

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every image the repository's Dockerfiles build from must be pinned by
// digest (tag@sha256:...), so a rebuild runs the reviewed base and not
// whatever the tag points to that day. Dependabot keeps the digests current.
func TestDockerfileBaseImagesArePinnedByDigest(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "Dockerfile*"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, filepath.Join("..", "egress-guard", "Dockerfile"))
	for _, want := range []string{"Dockerfile", "Dockerfile.runner", "Dockerfile.worker", "Dockerfile.egress-proxy"} {
		found := false
		for _, f := range files {
			if filepath.Base(f) == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s not found next to the module root", want)
		}
	}
	digest := regexp.MustCompile(`^[^@\s]+:[^@\s]+@sha256:[0-9a-f]{64}$`)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		stages := map[string]bool{}
		froms := 0
		for i, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || !strings.EqualFold(fields[0], "FROM") {
				continue
			}
			froms++
			args := fields[1:]
			for len(args) > 0 && strings.HasPrefix(args[0], "--") {
				args = args[1:]
			}
			if len(args) == 0 {
				t.Errorf("%s:%d: FROM without an image", f, i+1)
				continue
			}
			image := args[0]
			if !stages[strings.ToLower(image)] && image != "scratch" && !digest.MatchString(image) {
				t.Errorf("%s:%d: FROM %s is not pinned as tag@sha256:<digest>", f, i+1, image)
			}
			if len(args) >= 3 && strings.EqualFold(args[1], "AS") {
				stages[strings.ToLower(args[2])] = true
			}
		}
		if froms == 0 {
			t.Errorf("%s: no FROM line", f)
		}
	}
}

// Dockerfile.worker must install the same pinned ffuf release and SHA-256
// checksums as the main Dockerfile, verify sha256sum before extracting, and
// place the binary on /usr/local/bin/ffuf alongside /opt/wordlists.
func TestWorkerDockerfilePinsFfufMatchingMainDockerfile(t *testing.T) {
	parseArgs := func(path string) (string, map[string]string) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		args := map[string]string{}
		for _, line := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "ARG ") {
				continue
			}
			kv := strings.TrimSpace(strings.TrimPrefix(trimmed, "ARG "))
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				args[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		return text, args
	}

	_, mainArgs := parseArgs(filepath.Join("..", "Dockerfile"))
	workerText, workerArgs := parseArgs(filepath.Join("..", "Dockerfile.worker"))

	sha256Re := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, key := range []string{"FFUF_VERSION", "FFUF_SHA256_AMD64", "FFUF_SHA256_ARM64"} {
		want := mainArgs[key]
		got := workerArgs[key]
		if want == "" {
			t.Fatalf("Dockerfile missing ARG %s", key)
		}
		if got == "" {
			t.Fatalf("Dockerfile.worker missing ARG %s", key)
		}
		if got != want {
			t.Errorf("Dockerfile.worker %s = %q, want %q (matching Dockerfile)", key, got, want)
		}
		if strings.Contains(key, "SHA256") && !sha256Re.MatchString(got) {
			t.Errorf("Dockerfile.worker %s = %q is not a 64-hex SHA-256 digest", key, got)
		}
	}
	for _, needle := range []string{"sha256sum", "/usr/local/bin/ffuf", "FFUF_WORDLISTS_DIR=/opt/wordlists"} {
		if !strings.Contains(workerText, needle) {
			t.Errorf("Dockerfile.worker missing expected %q", needle)
		}
	}
}

// The Skill tool's base directory and ${SKILL_DIR} name the panel skill dir,
// and in sandbox mode the agent's Bash runs in the worker, so the worker must
// ship skills at the panel path for skill scripts/ and references/ to resolve.
func TestWorkerImageShipsSkillsAtPanelPath(t *testing.T) {
	read := func(f string) string {
		raw, err := os.ReadFile(filepath.Join("..", f))
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(raw), "\r\n", "\n")
	}
	for _, f := range []string{"Dockerfile", "Dockerfile.worker"} {
		if !strings.Contains(read(f), "\nCOPY skills/ /app/skills/\n") {
			t.Errorf("%s does not COPY skills/ to /app/skills/", f)
		}
	}
	if !strings.Contains(read("Dockerfile.worker"), "\nRUN chmod -R a+rX /app/skills\n") {
		t.Error("Dockerfile.worker does not make /app/skills readable by the worker user")
	}

	if _, err := os.Stat(filepath.Join("..", "skills", "api-recon", "wordlists", "api.txt")); err != nil {
		t.Errorf("skills/api-recon/wordlists/api.txt is not in the repository: %v", err)
	}

	for _, line := range strings.Split(read(".dockerignore"), "\n") {
		switch strings.TrimSpace(line) {
		case "skills", "skills/", "/skills", "skills/**":
			t.Errorf(".dockerignore excludes skills/ from the build context: %q", line)
		}
	}
}

// A skill that ships scripts must say where they are: without a path the agent
// has been seen inventing a download URL for a script the image already has.
func TestSkillsWithScriptsNameTheirPath(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("..", "skills", "*", "scripts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 {
		t.Fatal("no skill with a scripts directory found")
	}
	for _, dir := range dirs {
		skill := filepath.Join(filepath.Dir(dir), "SKILL.md")
		raw, err := os.ReadFile(skill)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ReplaceAll(string(raw), `"`, ""), "${SKILL_DIR}/scripts/") {
			t.Errorf("%s ships scripts/ but never refers to ${SKILL_DIR}/scripts/", skill)
		}
	}
}

// Agents reach for either downloader, so the worker has both.
func TestWorkerImageHasCurlAndWget(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "Dockerfile.worker"))
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(strings.ReplaceAll(string(raw), ";", " "))
	for _, tool := range []string{"curl", "wget"} {
		if !slices.Contains(words, tool) {
			t.Errorf("Dockerfile.worker does not install %s", tool)
		}
	}
}

// The worker and REA MCP images both install the pinned Android platform-tools
// adb client and the task-scoped adb shim/broker. Their platform-tools release
// must match, their checksums must be verified before extraction, and the build
// ARGs must be declared in the same FROM stage as the download RUN (with no
// orphaned duplicate FROM preceding it).
func TestAndroidPlatformToolsPinnedInWorkerAndReaImages(t *testing.T) {
	type stage struct {
		name      string
		lines     []string
		text      string
		args      map[string]string
		argExists map[string]bool
	}
	parseStages := func(path string) (string, []stage) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		var stages []stage
		var cur *stage
		for _, line := range strings.Split(text, "\n") {
			fields := strings.Fields(line)
			if len(fields) > 0 && strings.EqualFold(fields[0], "FROM") {
				rest := fields[1:]
				for len(rest) > 0 && strings.HasPrefix(rest[0], "--") {
					rest = rest[1:]
				}
				name := ""
				if len(rest) >= 3 && strings.EqualFold(rest[1], "AS") {
					name = rest[2]
				}
				stages = append(stages, stage{
					name:      name,
					args:      map[string]string{},
					argExists: map[string]bool{},
				})
				cur = &stages[len(stages)-1]
				continue
			}
			if cur == nil {
				continue
			}
			cur.lines = append(cur.lines, line)
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "ARG ") {
				kv := strings.TrimSpace(strings.TrimPrefix(trimmed, "ARG "))
				if k, v, ok := strings.Cut(kv, "="); ok {
					k = strings.TrimSpace(k)
					cur.args[k] = strings.TrimSpace(v)
					cur.argExists[k] = true
				} else if kv != "" {
					cur.argExists[kv] = true
				}
			}
		}
		for i := range stages {
			stages[i].text = strings.Join(stages[i].lines, "\n")
		}
		return text, stages
	}

	findPlatformToolsStage := func(name string, stages []stage) stage {
		for i, st := range stages {
			if i < len(stages)-1 && st.name == "" {
				t.Errorf("%s: orphaned unnamed FROM stage at index %d precedes another FROM", name, i)
			}
		}
		for _, st := range stages {
			if strings.Contains(st.text, "platform-tools_r${ANDROID_PLATFORM_TOOLS_VERSION}-linux.zip") {
				for _, reqArg := range []string{"TARGETARCH", "ANDROID_PLATFORM_TOOLS_VERSION", "ANDROID_PLATFORM_TOOLS_SHA256"} {
					if !st.argExists[reqArg] {
						t.Errorf("%s: platform-tools download stage is missing ARG %s in the same FROM stage", name, reqArg)
					}
				}
				return st
			}
		}
		t.Fatalf("%s: no FROM stage downloads platform-tools", name)
		return stage{}
	}

	workerText, workerStages := parseStages(filepath.Join("..", "Dockerfile.worker"))
	reaText, reaStages := parseStages(filepath.Join("..", "Dockerfile.mcp-rea"))
	workerStage := findPlatformToolsStage("Dockerfile.worker", workerStages)
	reaStage := findPlatformToolsStage("Dockerfile.mcp-rea", reaStages)

	sha256Re := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, key := range []string{"ANDROID_PLATFORM_TOOLS_VERSION", "ANDROID_PLATFORM_TOOLS_SHA256"} {
		want, got := workerStage.args[key], reaStage.args[key]
		if want == "" || got == "" {
			t.Fatalf("missing %s default in platform-tools stage of Dockerfile.worker or Dockerfile.mcp-rea", key)
		}
		if want != got {
			t.Errorf("%s differs between images: worker=%q rea=%q", key, want, got)
		}
		if strings.Contains(key, "SHA256") && !sha256Re.MatchString(want) {
			t.Errorf("%s = %q is not a 64-hex SHA-256 digest", key, want)
		}
	}
	for name, text := range map[string]string{"Dockerfile.worker": workerText, "Dockerfile.mcp-rea": reaText} {
		for _, needle := range []string{
			"platform-tools_r${ANDROID_PLATFORM_TOOLS_VERSION}-linux.zip",
			"sha256sum -c -",
			"/usr/local/lib/artex-adb/adb.real",
			"/out/artex-adb-broker",
			"/out/adb",
		} {
			if !strings.Contains(text, needle) {
				t.Errorf("%s missing %q", name, needle)
			}
		}
	}
	for _, needle := range []string{
		"COPY --from=wrap-build /out/adb /usr/local/bin/adb",
		"COPY --from=wrap-build /out/artex-adb-broker /usr/local/bin/artex-adb-broker",
	} {
		if !strings.Contains(workerText, needle) {
			t.Errorf("Dockerfile.worker missing %q", needle)
		}
	}
	if !strings.Contains(reaText, "COPY --from=build /out/ /usr/local/bin/") {
		t.Error("Dockerfile.mcp-rea does not install /out binaries on PATH")
	}
}

// Dockerfile.mcp-rea runs npm ci --ignore-scripts so it must fetch and
// SHA-256-verify frida's prebuilt N-API native binding matching the version
// locked in sandbox/rea/package-lock.json, and Dockerfile.worker must install
// the matching pinned Python frida + frida-tools client with --require-hashes.
func TestFridaPinnedInWorkerAndReaImages(t *testing.T) {
	rawLock, err := os.ReadFile(filepath.Join("rea", "package-lock.json"))
	if err != nil {
		t.Fatalf("read sandbox/rea/package-lock.json: %v", err)
	}
	var lock struct {
		Packages map[string]struct {
			Version string `json:"version"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(rawLock, &lock); err != nil {
		t.Fatalf("parse sandbox/rea/package-lock.json: %v", err)
	}
	wantFrida := lock.Packages["node_modules/frida"].Version
	if wantFrida == "" {
		t.Fatal("sandbox/rea/package-lock.json missing packages[node_modules/frida].version")
	}

	parseArgs := func(path string) (string, map[string]string) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		args := map[string]string{}
		for _, line := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "ARG ") {
				continue
			}
			kv := strings.TrimSpace(strings.TrimPrefix(trimmed, "ARG "))
			if k, v, ok := strings.Cut(kv, "="); ok {
				args[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		return text, args
	}

	reaText, reaArgs := parseArgs(filepath.Join("..", "Dockerfile.mcp-rea"))
	workerText, workerArgs := parseArgs(filepath.Join("..", "Dockerfile.worker"))

	if reaArgs["FRIDA_VERSION"] != wantFrida {
		t.Errorf("Dockerfile.mcp-rea FRIDA_VERSION = %q, want %q (matching sandbox/rea/package-lock.json)", reaArgs["FRIDA_VERSION"], wantFrida)
	}
	if workerArgs["FRIDA_VERSION"] != wantFrida {
		t.Errorf("Dockerfile.worker FRIDA_VERSION = %q, want %q (matching sandbox/rea/package-lock.json)", workerArgs["FRIDA_VERSION"], wantFrida)
	}
	if workerArgs["FRIDA_TOOLS_VERSION"] == "" {
		t.Error("Dockerfile.worker missing pinned ARG FRIDA_TOOLS_VERSION")
	}

	sha256Re := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, key := range []string{"FRIDA_NAPI_SHA256_AMD64", "FRIDA_NAPI_SHA256_ARM64"} {
		got := reaArgs[key]
		if !sha256Re.MatchString(got) {
			t.Errorf("Dockerfile.mcp-rea %s = %q is not a 64-hex SHA-256 digest", key, got)
		}
	}

	for _, needle := range []string{
		"npm ci --omit=dev --ignore-scripts",
		"frida-v${FRIDA_VERSION}-napi-v8-linux-${FRIDA_ARCH}.tar.gz",
		"build/frida_binding.node",
		"/opt/rea/node_modules/frida/build/frida_binding.node",
		"require('/opt/rea/node_modules/frida')",
	} {
		if !strings.Contains(reaText, needle) {
			t.Errorf("Dockerfile.mcp-rea missing %q", needle)
		}
	}

	for _, needle := range []string{
		"--require-hashes",
		"--no-build-isolation",
		"frida==${FRIDA_VERSION}",
		"frida-tools==${FRIDA_TOOLS_VERSION}",
		"import frida, frida_tools",
		"frida --version",
	} {
		if !strings.Contains(workerText, needle) {
			t.Errorf("Dockerfile.worker missing %q", needle)
		}
	}
}

// ---------------------------------------------------------------------------
// Supply-chain guards for Dockerfile RUN/FROM instructions.
//
// Everything below is a deliberately small, string-level checker: it is not a
// shell or Dockerfile interpreter. Each helper documents the rule it enforces
// and where it stops. Helpers are prefixed df to stay out of the way of the
// rest of package sandbox.
// ---------------------------------------------------------------------------

// dfInstruction is one logical Dockerfile instruction.
type dfInstruction struct {
	Line  int    // 1-based line of the instruction keyword
	Cmd   string // upper-case keyword: FROM, RUN, COPY, ADD, ...
	Text  string // everything after the keyword, continuation lines joined with a single space; heredoc bodies appended after a "\n"
	Stage int    // 0-based index of the FROM stage it belongs to (-1 before the first FROM)
}

// dfViolation is one finding of a guard rule.
type dfViolation struct {
	File, Rule string // Rule is one of "alpine-eol", "fetch-checksum", "clone-commit", "npm", "pip", "unpinned-installer"
	Line       int
	Text       string // the instruction Text, used for exception matching
	Msg        string
}

var dfHeredocRe = regexp.MustCompile(`<<(-?)["']?(\w+)["']?`)

// dfParse splits a Dockerfile into logical instructions.
//
// Rule: a logical instruction starts on a non-blank line whose first
// non-space character is not '#'. While a physical line ends with '\' the
// backslash is dropped and the next line is joined with a single space;
// comment and blank lines inside a continuation are skipped (Docker does the
// same). A RUN or COPY whose text holds heredoc markers (<<WORD, <<-WORD,
// quoted or not) gets the following physical lines appended after "\n" up to
// the terminator, in marker order.
//
// Limits: only the default escape character is supported; a "# escape="
// parser directive is not (no repository Dockerfile uses one). A shell
// arithmetic shift such as $((1<<3)) is indistinguishable from a heredoc
// marker and would swallow the rest of the file; <<< is excluded.
func dfParse(src string) []dfInstruction {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")
	var out []dfInstruction
	stage := -1
	for i := 0; i < len(lines); i++ {
		first := strings.TrimSpace(lines[i])
		if first == "" || first[0] == '#' {
			continue
		}
		startLine := i + 1
		text := lines[i]
		for strings.HasSuffix(strings.TrimRight(text, " \t"), "\\") {
			text = strings.TrimSuffix(strings.TrimRight(text, " \t"), "\\")
			j := i + 1
			for j < len(lines) {
				t := strings.TrimSpace(lines[j])
				if t == "" || t[0] == '#' {
					j++
					continue
				}
				break
			}
			if j >= len(lines) {
				i = len(lines) - 1
				break
			}
			i = j
			text = strings.TrimRight(text, " \t") + " " + strings.TrimLeft(lines[j], " \t")
		}
		t := strings.TrimSpace(text)
		cmd, rest := t, ""
		if k := strings.IndexAny(t, " \t"); k >= 0 {
			cmd, rest = t[:k], strings.TrimSpace(t[k:])
		}
		cmd = strings.ToUpper(cmd)
		if cmd == "RUN" || cmd == "COPY" {
			for _, m := range dfHeredocRe.FindAllStringSubmatchIndex(rest, -1) {
				if m[0] > 0 && rest[m[0]-1] == '<' {
					continue // <<< here-string
				}
				dash := rest[m[2]:m[3]] == "-"
				word := rest[m[4]:m[5]]
				for i+1 < len(lines) {
					i++
					rest += "\n" + lines[i]
					l := lines[i]
					if dash {
						l = strings.TrimLeft(l, "\t")
					}
					if l == word {
						break
					}
				}
			}
		}
		if cmd == "FROM" {
			stage++
		}
		out = append(out, dfInstruction{Line: startLine, Cmd: cmd, Text: rest, Stage: stage})
	}
	return out
}

// dfCommand is one simple command found by dfCommands.
type dfCommand struct {
	Words []string // whitespace fields, leading wrapper words removed
	Prev  string   // separator before it: "", ";", "&&", "||", "|", "&", "$(", "`", "(", "{", ")", "}", "\n"
	Next  string   // separator after it
	Pos   int      // byte offset of the command's start in text (for ordering)
}

func (c dfCommand) name() string { return dfCmdName(c.Words[0]) }

var (
	dfEnvAssignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	dfLeadingWord = map[string]bool{
		"if": true, "then": true, "else": true, "elif": true, "fi": true, "do": true, "done": true,
		"while": true, "until": true, "for": true, "in": true, "case": true, "esac": true, "!": true,
		"sudo": true, "env": true, "exec": true, "command": true, "time": true, "nice": true,
	}
)

// dfCmdName returns the command name of a shell word: quotes stripped, then
// path.Base, so /opt/bbot/bin/pip is "pip".
func dfCmdName(word string) string {
	w := strings.Trim(word, `"'`)
	if w == "" {
		return ""
	}
	return path.Base(w)
}

func dfSepAt(text string, i int) string {
	for _, s := range []string{"$(", "&&", "||"} {
		if strings.HasPrefix(text[i:], s) {
			return s
		}
	}
	switch text[i] {
	case ';', '|', '`', '(', ')', '{', '}', '\n':
		return string(text[i])
	case '&':
		// >&2, 2>&1, &>file are redirections, not command separators.
		if k := strings.LastIndexFunc(text[:i], func(r rune) bool { return r != ' ' && r != '\t' }); k >= 0 && text[k] == '>' {
			return ""
		}
		if i+1 < len(text) && (text[i+1] == '>' || (text[i+1] >= '0' && text[i+1] <= '9')) {
			return ""
		}
		return "&"
	}
	return ""
}

// dfCommands splits shell text into simple commands.
//
// Rule: the text is cut at "$(", "&&", "||", ";", "|", "&", "`", "(", ")",
// "{", "}" and newline (longest match first; ">&2", "2>&1" and "&>" are not
// separators); empty segments are skipped. In each segment the leading shell
// keywords (if then else elif fi do done while until for in case esac !),
// wrappers (sudo env exec command time nice) and VAR=value assignments are
// dropped.
//
// Limits: deliberately NOT quote-aware. A separator character inside quotes
// (an '&' in a quoted URL, a '{' in an awk program) still splits, and "${"
// up to its "}" is the only construct kept intact. Wrapper options such as
// "sudo -u x" are not understood. Good enough for the install patterns these
// Dockerfiles use; extend when a real file needs more.
func dfCommands(text string) []dfCommand {
	var out []dfCommand
	start, prev := 0, ""
	flush := func(end int, next string) {
		words := strings.Fields(text[start:end])
		for len(words) > 0 && (dfLeadingWord[words[0]] || dfEnvAssignRe.MatchString(words[0])) {
			words = words[1:]
		}
		if len(words) > 0 {
			out = append(out, dfCommand{Words: words, Prev: prev, Next: next, Pos: start})
		}
	}
	for i := 0; i < len(text); {
		if strings.HasPrefix(text[i:], "${") {
			if j := strings.IndexByte(text[i:], '}'); j >= 0 {
				i += j + 1
			} else {
				i = len(text)
			}
			continue
		}
		sep := dfSepAt(text, i)
		if sep == "" {
			i++
			continue
		}
		flush(i, sep)
		prev = sep
		i += len(sep)
		start = i
	}
	flush(len(text), "")
	return out
}

// dfRunBody drops leading RUN flags (--mount=..., --network=..., --security=...).
func dfRunBody(t string) string {
	for {
		t = strings.TrimLeft(t, " \t")
		if !strings.HasPrefix(t, "--") {
			return t
		}
		i := strings.IndexAny(t, " \t\n")
		if i < 0 {
			return ""
		}
		t = t[i:]
	}
}

func dfTrunc(words []string) string {
	s := strings.Join(words, " ")
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}

// dfAlpineEOL holds the end-of-life dates of the supported Alpine branches.
// Source: https://alpinelinux.org/releases.json, fetched 2026-12-18.
var dfAlpineEOL = map[string]string{
	"3.20": "2026-04-01",
	"3.21": "2026-11-01",
	"3.22": "2027-05-01",
	"3.23": "2027-11-01",
	"3.24": "2028-06-01",
	"3.25": "2028-11-01",
}

// dfAlpinePastEOL lists the branches 3.0 through 3.19. All of them reached
// end of life before 3.20 did; their exact dates do not matter to this check.
var dfAlpinePastEOL = map[string]bool{
	"3.0": true, "3.1": true, "3.2": true, "3.3": true, "3.4": true, "3.5": true, "3.6": true,
	"3.7": true, "3.8": true, "3.9": true, "3.10": true, "3.11": true, "3.12": true, "3.13": true,
	"3.14": true, "3.15": true, "3.16": true, "3.17": true, "3.18": true, "3.19": true,
}

var (
	dfAlpineTagRe    = regexp.MustCompile(`^(\d+)\.(\d+)`)
	dfAlpineSuffixRe = regexp.MustCompile(`-alpine(\d+\.\d+)`)
)

// dfCheckAlpine reports a FROM image whose Alpine branch is at or past end of
// life at now, or that does not name an Alpine branch at all.
//
// Rule: for repo "alpine" the tag must start with major.minor; for any other
// repo a "-alpine<major.minor>" tag suffix names the branch, and an "alpine"
// tag without a version is rejected. Images that do not mention Alpine are
// not checked. The digest is ignored.
//
// Limits: the dfAlpineEOL table is maintained by hand (an unknown branch
// fails and asks for the date); images that are Alpine-based without saying so
// in the tag (for example a bare "node:22") are not detected.
func dfCheckAlpine(image string, now time.Time) string {
	ref, _, _ := strings.Cut(image, "@")
	repo, tag := ref, ""
	if c := strings.LastIndex(ref, ":"); c > strings.LastIndex(ref, "/") {
		repo, tag = ref[:c], ref[c+1:]
	}
	var branch string
	if path.Base(repo) == "alpine" {
		m := dfAlpineTagRe.FindStringSubmatch(tag)
		if m == nil {
			return fmt.Sprintf("FROM %s: names no Alpine release branch (use alpine:<major>.<minor>.<patch>)", image)
		}
		branch = m[1] + "." + m[2]
	} else if m := dfAlpineSuffixRe.FindStringSubmatch(tag); m != nil {
		branch = m[1]
	} else if strings.Contains(tag, "alpine") {
		return fmt.Sprintf("FROM %s: names no Alpine branch; use -alpine<major.minor>", image)
	} else {
		return ""
	}
	if dfAlpinePastEOL[branch] {
		return fmt.Sprintf("FROM %s: Alpine %s reached end of life (before Alpine 3.20); move to a supported branch (see https://alpinelinux.org/releases.json)", image, branch)
	}
	date, ok := dfAlpineEOL[branch]
	if !ok {
		return fmt.Sprintf("FROM %s: Alpine branch %s is not in dfAlpineEOL; add its end-of-life date from https://alpinelinux.org/releases.json", image, branch)
	}
	eol, err := time.Parse("2006-01-02", date)
	if err != nil {
		return fmt.Sprintf("FROM %s: dfAlpineEOL[%q] = %q is not a date", image, branch, date)
	}
	if !now.Before(eol) {
		return fmt.Sprintf("FROM %s: Alpine %s reached end of life on %s; move to a supported branch (see https://alpinelinux.org/releases.json)", image, branch, date)
	}
	return ""
}

// dfFinding is a rule finding inside one RUN, before file/line are attached.
type dfFinding struct{ Rule, Msg string }

var dfShortFlagRe = regexp.MustCompile(`^-[A-Za-z]+$`)

func dfIsFetch(c dfCommand) bool {
	switch c.name() {
	case "wget":
		for _, w := range c.Words {
			if w == "--spider" {
				return false
			}
		}
		return true
	case "curl":
		if c.Next == "|" {
			return true
		}
		for _, w := range c.Words[1:] {
			switch {
			case w == "-o", w == "-O", w == "--output", strings.HasPrefix(w, "--output="),
				w == "--remote-name", w == "--remote-name-all":
				return true
			case dfShortFlagRe.MatchString(w) && strings.ContainsAny(w, "oO"):
				return true
			case strings.HasPrefix(w, ">") && !strings.HasPrefix(w, ">&"), strings.HasPrefix(w, "1>"):
				return true
			}
		}
	}
	return false
}

func dfIsChecksum(c dfCommand) bool {
	if n := c.name(); n != "sha256sum" && n != "sha512sum" {
		return false
	}
	if c.Prev == "$(" || c.Prev == "`" {
		return true
	}
	for _, w := range c.Words[1:] {
		if w == "-c" || w == "--check" || (dfShortFlagRe.MatchString(w) && strings.Contains(w, "c")) {
			return true
		}
	}
	return false
}

func dfIsClone(c dfCommand) bool {
	if c.name() != "git" {
		return false
	}
	ws := c.Words[1:]
	for i := 0; i < len(ws); i++ {
		switch {
		case ws[i] == "-C" || ws[i] == "-c":
			i++
		case strings.HasPrefix(ws[i], "-"):
		default:
			return ws[i] == "clone"
		}
	}
	return false
}

func dfIsCommitCheck(c dfCommand) bool {
	if c.name() != "git" {
		return false
	}
	seen := false
	for _, w := range c.Words[1:] {
		w = strings.Trim(w, `"'`)
		if seen && w == "HEAD" {
			return true
		}
		if w == "rev-parse" {
			seen = true
		}
	}
	return false
}

// dfFetchFindings applies the fetch-checksum and clone-commit rules to the
// text of one logical RUN.
//
// Rule: every curl/wget download must be followed, in the same RUN and before
// the next download, by a sha256sum/sha512sum check; every git clone must be
// followed, before the next clone, by `git rev-parse HEAD`. A curl counts as
// a download only if it writes a file (-o, -O, --output, --remote-name, a
// short-flag cluster holding o or O, or a > redirect) or pipes its body
// (Next is "|"); a curl that neither writes nor pipes cannot install
// anything and needs no checksum. wget always counts, except --spider. A
// checksum counts only if it verifies (-c/--check or a short cluster with c)
// or if its output is captured with $( or a backtick for comparison; a bare
// `sha256sum file` that only prints does not.
//
// Limits: no credit across RUN instructions; the comparison of a captured
// checksum or commit with the pinned value is not verified, only that it is
// computed; `apt-get install curl` is not a fetch because curl is not the
// command word; see dfCommands for the shell-splitting limits.
func dfFetchFindings(text string) []dfFinding {
	var out []dfFinding
	var fetch, clone string
	for _, c := range dfCommands(text) {
		switch {
		case dfIsFetch(c):
			if fetch != "" {
				out = append(out, dfFinding{"fetch-checksum", fetch})
			}
			fetch = fmt.Sprintf("%s download is not followed by a sha256sum/sha512sum check in the same RUN: %s", c.name(), dfTrunc(c.Words))
		case dfIsChecksum(c):
			fetch = ""
		case dfIsClone(c):
			if clone != "" {
				out = append(out, dfFinding{"clone-commit", clone})
			}
			clone = "git clone is not followed by `git rev-parse HEAD` compared to a pinned commit in the same RUN: " + dfTrunc(c.Words)
		case dfIsCommitCheck(c):
			clone = ""
		}
	}
	if fetch != "" {
		out = append(out, dfFinding{"fetch-checksum", fetch})
	}
	if clone != "" {
		out = append(out, dfFinding{"clone-commit", clone})
	}
	return out
}

// dfCheckFetches returns the messages of dfFetchFindings.
func dfCheckFetches(text string) []string {
	var msgs []string
	for _, f := range dfFetchFindings(text) {
		msgs = append(msgs, f.Msg)
	}
	return msgs
}

var dfNpmForbidden = map[string]bool{
	"install": true, "i": true, "in": true, "ins": true, "inst": true, "insta": true, "instal": true,
	"isnt": true, "isnta": true, "isntal": true, "isntall": true, "add": true,
	"install-test": true, "it": true, "install-ci-test": true, "cit": true,
}

// dfStageCopiesLock reports whether a COPY or ADD in the given stage names a
// package-lock.json or npm-shrinkwrap.json as a source (also for --from=
// copies).
//
// Limits: the lock must be copied explicitly in the same stage; a `COPY . .`
// does not count, and neither does a lock copied in an earlier stage.
func dfStageCopiesLock(instrs []dfInstruction, stage int) bool {
	for _, in := range instrs {
		if in.Stage != stage || (in.Cmd != "COPY" && in.Cmd != "ADD") {
			continue
		}
		var words []string
		for _, w := range strings.Fields(in.Text) {
			if !strings.HasPrefix(w, "--") {
				words = append(words, w)
			}
		}
		if len(words) < 2 {
			continue
		}
		for _, w := range words[:len(words)-1] {
			if b := path.Base(strings.Trim(w, `"'`)); b == "package-lock.json" || b == "npm-shrinkwrap.json" {
				return true
			}
		}
	}
	return false
}

// dfCheckNpm applies the npm rule to the text of one RUN.
//
// Rule: npm install/add and their aliases (and install-test/ci-test, which
// run scripts) are forbidden; npm ci is allowed only with --ignore-scripts
// and only in a stage that COPYs a package-lock.json (stageCopiesLock).
//
// Limits: the subcommand is the first word not starting with "-", so an
// option value placed before the subcommand confuses it; yarn and pnpm are
// not checked.
func dfCheckNpm(text string, stageCopiesLock bool) []string {
	var msgs []string
	for _, c := range dfCommands(text) {
		if c.name() != "npm" {
			continue
		}
		sub := ""
		for _, w := range c.Words[1:] {
			if !strings.HasPrefix(w, "-") {
				sub = w
				break
			}
		}
		switch {
		case dfNpmForbidden[sub]:
			msgs = append(msgs, fmt.Sprintf("npm %s is forbidden in RUN: use npm ci --ignore-scripts with a committed package-lock.json", sub))
		case sub == "ci":
			ignore := false
			for _, w := range c.Words {
				if w == "--ignore-scripts" {
					ignore = true
				}
			}
			if !ignore {
				msgs = append(msgs, "npm ci must carry --ignore-scripts")
			}
			if !stageCopiesLock {
				msgs = append(msgs, "npm ci in a stage that does not COPY a package-lock.json")
			}
		}
	}
	return msgs
}

var (
	dfPipNameRe    = regexp.MustCompile(`^pip(3(\.\d+)?)?$`)
	dfPythonNameRe = regexp.MustCompile(`^python(3(\.\d+)?)?$`)
)

// dfCheckPip applies the pip rule to the text of one RUN.
//
// Rule: `pip install` (also python -m pip, uv pip) must carry
// --require-hashes and a requirements file (-r f, -rf, --requirement f,
// --requirement=f). Other subcommands (uninstall, freeze, ...) are ignored.
//
// Limits: whether the requirements file really holds hashes is not checked
// (--require-hashes makes pip itself enforce that at build time); the
// subcommand is the first word after pip not starting with "-".
func dfCheckPip(text string) []string {
	var msgs []string
	for _, c := range dfCommands(text) {
		var args []string
		switch n := c.name(); {
		case dfPipNameRe.MatchString(n):
			args = c.Words[1:]
		case dfPythonNameRe.MatchString(n):
			for k := 1; k+1 < len(c.Words); k++ {
				if c.Words[k] == "-m" && c.Words[k+1] == "pip" {
					args = c.Words[k+2:]
					break
				}
			}
		case n == "uv":
			if len(c.Words) > 1 && c.Words[1] == "pip" {
				args = c.Words[2:]
			}
		}
		sub := ""
		for _, w := range args {
			if !strings.HasPrefix(w, "-") {
				sub = w
				break
			}
		}
		if sub != "install" {
			continue
		}
		hashes, req := false, false
		for _, w := range args {
			switch {
			case w == "--require-hashes":
				hashes = true
			case w == "-r" || w == "--requirement" || strings.HasPrefix(w, "--requirement="):
				req = true
			case strings.HasPrefix(w, "-r") && !strings.HasPrefix(w, "--") && len(w) > 2:
				req = true
			}
		}
		if !hashes || !req {
			msgs = append(msgs, "pip install must use --require-hashes -r <lockfile>: "+dfTrunc(c.Words))
		}
	}
	return msgs
}

// dfCheckInstallers applies the unpinned-installer rule to the text of one RUN.
//
// Rule: a small denylist of build-time installers that resolve their own
// dependencies with no pins or hashes. It guards against reintroducing bbot's
// build-time dependency installer (--install-all-deps), which the panel image
// replaced with pinned, verified module dependencies. The command is matched
// by basename, so /opt/bbot/bin/bbot is covered as well as the
// /usr/local/bin/bbot wrapper. Extend it when another installer appears.
//
// Limits: only the listed command and flag spellings are recognised.
func dfCheckInstallers(text string) []string {
	var msgs []string
	for _, c := range dfCommands(text) {
		if c.name() != "bbot" {
			continue
		}
		for _, w := range c.Words[1:] {
			if w == "--install-all-deps" {
				msgs = append(msgs, "bbot --install-all-deps downloads module dependencies without pins or hashes")
				break
			}
		}
	}
	return msgs
}

// dfCheckDockerfile runs every guard rule over one Dockerfile. file is the key
// reported in violations.
//
// Rule: each FROM image goes through dfCheckAlpine (skipping --flags,
// scratch and earlier stage names); each RUN (leading --flags dropped) goes
// through the fetch, npm, pip and installer checks, npm with the lock-copy
// state of the RUN's own stage.
func dfCheckDockerfile(file, src string, now time.Time) []dfViolation {
	instrs := dfParse(src)
	var out []dfViolation
	stages := map[string]bool{}
	add := func(in dfInstruction, rule, msg string) {
		out = append(out, dfViolation{File: file, Rule: rule, Line: in.Line, Text: in.Text, Msg: msg})
	}
	for _, in := range instrs {
		switch in.Cmd {
		case "FROM":
			args := strings.Fields(in.Text)
			for len(args) > 0 && strings.HasPrefix(args[0], "--") {
				args = args[1:]
			}
			if len(args) == 0 {
				continue
			}
			image := args[0]
			if image != "scratch" && !stages[strings.ToLower(image)] {
				if msg := dfCheckAlpine(image, now); msg != "" {
					add(in, "alpine-eol", msg)
				}
			}
			if len(args) >= 3 && strings.EqualFold(args[1], "AS") {
				stages[strings.ToLower(args[2])] = true
			}
		case "RUN":
			body := dfRunBody(in.Text)
			for _, f := range dfFetchFindings(body) {
				add(in, f.Rule, f.Msg)
			}
			for _, m := range dfCheckNpm(body, dfStageCopiesLock(instrs, in.Stage)) {
				add(in, "npm", m)
			}
			for _, m := range dfCheckPip(body) {
				add(in, "pip", m)
			}
			for _, m := range dfCheckInstallers(body) {
				add(in, "unpinned-installer", m)
			}
		}
	}
	return out
}

// dfPinException excuses violations of Rule in File whose instruction Text contains every string in Contains.
type dfPinException struct {
	File     string
	Rule     string
	Contains []string
	Reason   string
}

// Each entry is a follow-up. The real-file test fails when an entry no longer
// matches any violation, so delete the entry when the fix lands. The list is
// empty: every scanned Dockerfile passes every rule.
var dfPinExceptions = []dfPinException{}

// dfApplyExceptions removes the violations excused by ex and returns the
// exceptions that matched nothing (stale). A violation is excused when an
// exception has the same File and Rule and every Contains string occurs in the
// violation's Text.
func dfApplyExceptions(vs []dfViolation, ex []dfPinException) (remaining []dfViolation, stale []dfPinException) {
	used := make([]bool, len(ex))
	for _, v := range vs {
		excused := false
		for i, e := range ex {
			if e.File != v.File || e.Rule != v.Rule {
				continue
			}
			ok := true
			for _, s := range e.Contains {
				if !strings.Contains(v.Text, s) {
					ok = false
					break
				}
			}
			if ok {
				used[i] = true
				excused = true
			}
		}
		if !excused {
			remaining = append(remaining, v)
		}
	}
	for i, e := range ex {
		if !used[i] {
			stale = append(stale, e)
		}
	}
	return remaining, stale
}

// dfDockerfileGuardFiles lists the Dockerfiles the guards scan: every
// ../Dockerfile* plus ../egress-guard/Dockerfile.
func dfDockerfileGuardFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "Dockerfile*"))
	if err != nil {
		t.Fatal(err)
	}
	return append(files, filepath.Join("..", "egress-guard", "Dockerfile"))
}

// dfGuardKey turns ../egress-guard/Dockerfile into egress-guard/Dockerfile.
func dfGuardKey(p string) string {
	rel, err := filepath.Rel("..", p)
	if err != nil {
		rel = p
	}
	return filepath.ToSlash(rel)
}

// TestDockerfileSupplyChainGuards runs every guard over the real Dockerfiles.
// The alpine-eol rule compares against time.Now(), so a pinned branch starts
// failing on the day it reaches end of life; that is intended, it forces the
// base-image bump.
func TestDockerfileSupplyChainGuards(t *testing.T) {
	scanned := map[string]bool{}
	var all []dfViolation
	for _, f := range dfDockerfileGuardFiles(t) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		key := dfGuardKey(f)
		scanned[key] = true
		all = append(all, dfCheckDockerfile(key, string(raw), time.Now())...)
	}
	for _, e := range dfPinExceptions {
		if !scanned[e.File] {
			t.Errorf("exception for %s [%s]: file is not among the scanned Dockerfiles", e.File, e.Rule)
		}
	}
	remaining, stale := dfApplyExceptions(all, dfPinExceptions)
	for _, v := range remaining {
		t.Errorf("%s:%d: [%s] %s", v.File, v.Line, v.Rule, v.Msg)
	}
	for _, e := range stale {
		t.Errorf("stale exception for %s [%s] (contains %q): it matches no violation any more; remove it", e.File, e.Rule, e.Contains)
	}
}

func TestDockerfileGuardParse(t *testing.T) {
	t.Run("continuation", func(t *testing.T) {
		ins := dfParse("FROM a\nRUN curl \\\n  -o x u\n")
		if len(ins) != 2 || ins[1].Cmd != "RUN" || ins[1].Line != 2 || ins[1].Text != "curl -o x u" {
			t.Fatalf("got %+v", ins)
		}
	})
	t.Run("comment and blank inside continuation", func(t *testing.T) {
		ins := dfParse("RUN a \\\n  # note\n\n  && b\nCOPY x y\n")
		if len(ins) != 2 || ins[0].Text != "a && b" || ins[1].Cmd != "COPY" || ins[1].Line != 5 {
			t.Fatalf("got %+v", ins)
		}
	})
	t.Run("CRLF", func(t *testing.T) {
		ins := dfParse("FROM a\r\nRUN x \\\r\n  y\r\n")
		if len(ins) != 2 || ins[1].Text != "x y" {
			t.Fatalf("got %+v", ins)
		}
	})
	t.Run("heredoc", func(t *testing.T) {
		ins := dfParse("RUN <<EOF\ncurl -o /x https://e\nEOF\nCOPY a b\n")
		if len(ins) != 2 || ins[0].Text != "<<EOF\ncurl -o /x https://e\nEOF" || ins[1].Cmd != "COPY" {
			t.Fatalf("got %+v", ins)
		}
	})
	t.Run("stages", func(t *testing.T) {
		ins := dfParse("ARG X=1\nFROM a\nRUN x\nFROM b\nRUN y\n")
		var got []int
		for _, in := range ins {
			got = append(got, in.Stage)
		}
		if fmt.Sprint(got) != "[-1 0 0 1 1]" {
			t.Fatalf("stages = %v", got)
		}
	})
}

func TestDockerfileGuardAlpine(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	digest := "@sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		image string
		now   time.Time
		want  string // "" means no finding; otherwise a substring of the message
	}{
		{"alpine:3.25.1" + digest, now, ""},
		{"alpine:3.20", now, "end of life"},
		{"alpine:3.21.3", now, "end of life"},
		{"alpine:3.22", now, ""},
		{"alpine:3.19", now, "end of life"},
		{"golang:1.26-alpine3.20", now, "end of life"},
		{"golang:1.26.12-alpine3.23", now, ""},
		{"node:22-alpine", now, "no Alpine branch"},
		{"alpine:edge", now, "no Alpine release branch"},
		{"alpine:latest", now, "no Alpine release branch"},
		{"alpine:9.99", now, "add its end-of-life date"},
		{"debian:bookworm-slim", now, ""},
		{"docker.io/library/alpine:3.20", now, "end of life"},
		{"alpine:3.24", time.Date(2028, 7, 1, 0, 0, 0, 0, time.UTC), "end of life"},
	}
	for _, c := range cases {
		t.Run(c.image+"@"+c.now.Format("2006-01-02"), func(t *testing.T) {
			got := dfCheckAlpine(c.image, c.now)
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Fatalf("dfCheckAlpine(%q) = %q, want substring %q", c.image, got, c.want)
			}
		})
	}
}

func TestDockerfileGuardFetches(t *testing.T) {
	cases := []struct {
		name, text string
		want       int
		rule, sub  string
	}{
		{"curl -o with sha256sum -c", `curl -fsSL -o /tmp/f https://x && echo "$S  /tmp/f" | sha256sum -c -`, 0, "", ""},
		{"curl -o with captured sha256sum", `curl -fsSLo f u; got="$(sha256sum f | cut -d' ' -f1)"; [ "$got" = "$W" ]`, 0, "", ""},
		{"curl -fsSLo no check", `curl -fsSLo f https://x`, 1, "fetch-checksum", "curl download"},
		{"curl -O no check", `curl -O https://x/f`, 1, "fetch-checksum", "curl download"},
		{"curl piped to tar", `curl -fsSL https://x | tar -xz -C /opt`, 1, "fetch-checksum", "curl download"},
		{"curl piped to sh", `curl -fsSL https://x | sh`, 1, "fetch-checksum", "curl download"},
		{"wget no check", `wget https://x/f`, 1, "fetch-checksum", "wget download"},
		{"wget spider", `wget --spider https://x/f`, 0, "", ""},
		{"curl health probe", `curl -fsS http://127.0.0.1:8080/healthz`, 0, "", ""},
		{"two fetches one check", `curl -o a u1 && curl -o b u2 && sha256sum -c s`, 1, "fetch-checksum", "curl download"},
		{"checksum before fetch", `sha256sum -c s && curl -o f u`, 1, "fetch-checksum", "curl download"},
		{"bare sha256sum prints only", `curl -o f u && sha256sum f`, 1, "fetch-checksum", "curl download"},
		{"sha512sum -c", `curl -o f u && sha512sum -c s`, 0, "", ""},
		{"apt-get install curl", `apt-get install -y curl wget git`, 0, "", ""},
		{"clone with commit check", `git clone --depth 1 --branch v1 https://x /o; commit="$(git -C /o rev-parse HEAD)"; [ "$commit" = "$WANT" ]`, 0, "", ""},
		{"clone without commit check", `git clone --depth 1 https://x /o`, 1, "clone-commit", "git clone"},
		{"clone with -c option", `git -c advice.detachedHead=false clone https://x /o`, 1, "clone-commit", "git clone"},
		{"stderr redirect does not split", `echo "x" >&2; curl -o f u; echo "$S f" | sha256sum -c -`, 0, "", ""},
		{"fd duplication", `curl -o f u 2>&1 | sha256sum -c -`, 0, "", ""},
		{"brace variable", `curl -fsSL -o /x/${V}.tgz https://x/${V}.tgz && echo "$S" | sha256sum -c -`, 0, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := dfFetchFindings(c.text)
			if len(got) != c.want {
				t.Fatalf("findings = %+v, want %d", got, c.want)
			}
			if c.want == 1 && (got[0].Rule != c.rule || !strings.Contains(got[0].Msg, c.sub)) {
				t.Fatalf("finding = %+v, want rule %s containing %q", got[0], c.rule, c.sub)
			}
			if n := len(dfCheckFetches(c.text)); n != c.want {
				t.Fatalf("dfCheckFetches returned %d messages, want %d", n, c.want)
			}
		})
	}
	t.Run("RUN flags are dropped", func(t *testing.T) {
		src := "FROM debian:bookworm-slim\nRUN --mount=type=cache,target=/x curl -o f u && sha256sum -c s\n"
		if vs := dfCheckDockerfile("Dockerfile", src, time.Now()); len(vs) != 0 {
			t.Fatalf("violations = %+v", vs)
		}
	})
	t.Run("no credit across RUN", func(t *testing.T) {
		src := "FROM debian:bookworm-slim\nRUN curl -o f u\nRUN sha256sum -c s\n"
		if vs := dfCheckDockerfile("Dockerfile", src, time.Now()); len(vs) != 1 || vs[0].Rule != "fetch-checksum" || vs[0].Line != 2 {
			t.Fatalf("violations = %+v", vs)
		}
	})
}

func TestDockerfileGuardNpm(t *testing.T) {
	cases := []struct {
		name, text string
		lock       bool
		want       string // "" means no finding
	}{
		{"npm install", `npm install`, true, "forbidden"},
		{"npm i -g", `npm i -g x`, true, "forbidden"},
		{"npm install -g scoped", `npm install -g @playwright/mcp@1`, true, "forbidden"},
		{"npm ci without ignore-scripts", `npm ci`, true, "--ignore-scripts"},
		{"npm ci ok", `npm ci --ignore-scripts`, true, ""},
		{"npm ci without lock", `npm ci --ignore-scripts`, false, "package-lock.json"},
		{"npm run build", `npm run build`, false, ""},
		{"npm ci omit dev", `npm ci --omit=dev --ignore-scripts`, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(dfCheckNpm(c.text, c.lock), "; ")
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Fatalf("messages = %q, want substring %q", got, c.want)
			}
		})
	}
	check := func(src string) []dfViolation { return dfCheckDockerfile("Dockerfile", src, time.Now()) }
	t.Run("lock copied only in an earlier stage", func(t *testing.T) {
		vs := check("FROM debian:bookworm-slim AS a\nCOPY package-lock.json ./\nFROM debian:bookworm-slim\nRUN npm ci --ignore-scripts\n")
		if len(vs) != 1 || vs[0].Rule != "npm" || !strings.Contains(vs[0].Msg, "package-lock.json") {
			t.Fatalf("violations = %+v", vs)
		}
	})
	t.Run("lock copied in the same stage", func(t *testing.T) {
		vs := check("FROM debian:bookworm-slim\nCOPY a/package.json a/package-lock.json ./\nRUN npm ci --omit=dev --ignore-scripts\n")
		if len(vs) != 0 {
			t.Fatalf("violations = %+v", vs)
		}
	})
	t.Run("COPY dot does not count", func(t *testing.T) {
		vs := check("FROM debian:bookworm-slim\nCOPY . .\nRUN npm ci --ignore-scripts\n")
		if len(vs) != 1 {
			t.Fatalf("violations = %+v", vs)
		}
	})
}

func TestDockerfileGuardPip(t *testing.T) {
	cases := []struct {
		name, text string
		fail       bool
	}{
		{"pip install plain", `pip install requests`, true},
		{"pip hashes", `pip install --require-hashes -r /tmp/r.lock`, false},
		{"pip3 flags", `pip3 install --no-cache-dir --break-system-packages --require-hashes -r /tmp/r.txt`, false},
		{"python -m pip", `python -m pip install x`, true},
		{"python3.12 -m pip hashes", `python3.12 -m pip install --require-hashes -r f`, false},
		{"venv pip path", `/opt/bbot/bin/pip install --no-cache-dir --require-hashes -r /tmp/l`, false},
		{"venv pip uninstall", `/opt/bbot/bin/pip uninstall -y orjson`, false},
		{"requirements without hashes", `pip install -r f`, true},
		{"hashes without requirements", `pip install --require-hashes requests==1`, true},
		{"--requirement=", `pip install --require-hashes --requirement=/f`, false},
		{"-rfile", `pip install --require-hashes -r/f`, false},
		{"uv plain", `uv pip install x`, true},
		{"uv hashes", `uv pip install --require-hashes -r f`, false},
		{"python -m venv", `python -m venv /opt/x`, false},
		{"pip freeze", `pip freeze`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := dfCheckPip(c.text)
			if (len(got) != 0) != c.fail {
				t.Fatalf("messages = %q, want fail=%v", got, c.fail)
			}
		})
	}
	t.Run("continuation lines", func(t *testing.T) {
		src := "FROM debian:bookworm-slim\nRUN pip install --no-cache-dir --require-hashes --only-binary :all: \\\n    --extra-index-url https://x \\\n    -r /tmp/requirements.lock\n"
		if vs := dfCheckDockerfile("Dockerfile", src, time.Now()); len(vs) != 0 {
			t.Fatalf("violations = %+v", vs)
		}
	})
}

func TestDockerfileGuardInstallers(t *testing.T) {
	if got := dfCheckInstallers(`bbot -y --install-all-deps`); len(got) != 1 || !strings.Contains(got[0], "--install-all-deps") {
		t.Fatalf("messages = %q", got)
	}
	if got := dfCheckInstallers(`/opt/bbot/bin/bbot -y --install-all-deps`); len(got) != 1 {
		t.Fatalf("messages = %q", got)
	}
	if got := dfCheckInstallers(`bbot --version`); len(got) != 0 {
		t.Fatalf("messages = %q", got)
	}
}

func TestDockerfileGuardExceptions(t *testing.T) {
	v := dfViolation{File: "Dockerfile", Rule: "unpinned-installer", Line: 3, Text: "bbot -y --install-all-deps && sed x", Msg: "m"}
	match := dfPinException{File: "Dockerfile", Rule: "unpinned-installer", Contains: []string{"--install-all-deps", "sed x"}}
	t.Run("matched violation is removed", func(t *testing.T) {
		rem, stale := dfApplyExceptions([]dfViolation{v}, []dfPinException{match})
		if len(rem) != 0 || len(stale) != 0 {
			t.Fatalf("remaining=%+v stale=%+v", rem, stale)
		}
	})
	t.Run("missing Contains string does not match", func(t *testing.T) {
		ex := match
		ex.Contains = []string{"--install-all-deps", "not there"}
		rem, stale := dfApplyExceptions([]dfViolation{v}, []dfPinException{ex})
		if len(rem) != 1 || len(stale) != 1 {
			t.Fatalf("remaining=%+v stale=%+v", rem, stale)
		}
	})
	t.Run("different rule does not match", func(t *testing.T) {
		ex := match
		ex.Rule = "pip"
		rem, stale := dfApplyExceptions([]dfViolation{v}, []dfPinException{ex})
		if len(rem) != 1 || len(stale) != 1 {
			t.Fatalf("remaining=%+v stale=%+v", rem, stale)
		}
	})
	t.Run("unused exception is stale", func(t *testing.T) {
		rem, stale := dfApplyExceptions(nil, []dfPinException{match})
		if len(rem) != 0 || len(stale) != 1 {
			t.Fatalf("remaining=%+v stale=%+v", rem, stale)
		}
	})
}
