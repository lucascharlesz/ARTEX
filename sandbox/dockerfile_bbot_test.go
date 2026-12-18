package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readNormalized(t *testing.T, rel string) string {
	t.Helper()
	p := filepath.Join("..", rel)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

// The panel image must not let bbot fetch module dependencies on its own: the
// tool binaries are pinned by digest and everything else comes from locks.
func TestPanelDockerfilePinsBbotModuleDependencies(t *testing.T) {
	df := readNormalized(t, "Dockerfile")
	if strings.Contains(df, "--install-all-deps") {
		t.Errorf("../Dockerfile still contains --install-all-deps")
	}
	args := map[string]string{}
	argRe := regexp.MustCompile(`^ARG\s+([A-Za-z0-9_]+)=(.*)$`)
	for _, line := range strings.Split(df, "\n") {
		if m := argRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			args[m[1]] = strings.TrimSpace(m[2])
		}
	}
	sha := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, x := range []string{"GOWITNESS", "FINGERPRINTX", "LEGBA"} {
		if args[x+"_VERSION"] == "" {
			t.Errorf("../Dockerfile: ARG %s_VERSION missing or empty", x)
		}
		for _, k := range []string{x + "_SHA256_AMD64", x + "_SHA256_ARM64"} {
			if !sha.MatchString(args[k]) {
				t.Errorf("../Dockerfile: ARG %s missing or not a sha256 hex digest: %q", k, args[k])
			}
		}
	}
	for _, want := range []string{
		"--require-hashes --no-deps -r /tmp/requirements-bbot-modules.lock",
		"npm ci --ignore-scripts",
		"COPY deploy/bbot/bbot /usr/local/bin/bbot",
		"COPY --from=bbot-tools /out/ /opt/bbot-deps/tools/",
		"Setup succeeded for",
		"sha256sum",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("../Dockerfile does not contain %q", want)
		}
	}
}

// parseRequirements returns name -> version and name -> whether a hash line
// follows the requirement before the next one.
func parseRequirements(t *testing.T, rel string) (map[string]string, map[string]bool) {
	t.Helper()
	versions := map[string]string{}
	hashed := map[string]bool{}
	cur := ""
	for _, line := range strings.Split(readNormalized(t, rel), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if cur != "" && strings.Contains(line, "--hash=sha256:") {
				hashed[cur] = true
			}
			continue
		}
		i := strings.Index(line, "==")
		if i < 0 {
			t.Errorf("%s: cannot parse requirement line %q", rel, line)
			cur = ""
			continue
		}
		cur = strings.ToLower(strings.TrimSpace(line[:i]))
		rest := line[i+2:]
		if j := strings.IndexAny(rest, " ;\\"); j >= 0 {
			rest = rest[:j]
		}
		versions[cur] = rest
		hashed[cur] = false
		if strings.Contains(line, "--hash=sha256:") {
			hashed[cur] = true
		}
	}
	return versions, hashed
}

func TestBbotModuleLockIsHashedAndAgreesWithBaseLock(t *testing.T) {
	mod, hashed := parseRequirements(t, "requirements-bbot-modules.lock")
	base, _ := parseRequirements(t, "requirements-bbot.lock")
	for name, ok := range hashed {
		if !ok {
			t.Errorf("requirements-bbot-modules.lock: %s has no --hash=sha256: line", name)
		}
	}
	for _, n := range []string{"asyncpg", "baddns", "badsecrets", "aiosqlite", "pyyaml", "wafw00f"} {
		if _, ok := mod[n]; !ok {
			t.Errorf("requirements-bbot-modules.lock does not pin %s", n)
		}
	}
	for name, mv := range mod {
		if bv, ok := base[name]; ok && bv != mv {
			t.Errorf("%s: requirements-bbot-modules.lock has %s, requirements-bbot.lock has %s", name, mv, bv)
		}
	}
}

func TestBbotWrapperDisablesDependencyInstall(t *testing.T) {
	w := readNormalized(t, filepath.Join("deploy", "bbot", "bbot"))
	for _, want := range []string{`exec /opt/bbot/bin/bbot --no-deps "$@"`, "/opt/bbot-deps/core-deps-marker"} {
		if !strings.Contains(w, want) {
			t.Errorf("../deploy/bbot/bbot does not contain %q", want)
		}
	}
	lockRel := filepath.Join("deploy", "bbot", "retirejs", "package-lock.json")
	var lock struct {
		Packages map[string]struct {
			Version   string `json:"version"`
			Resolved  string `json:"resolved"`
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(readNormalized(t, lockRel)), &lock); err != nil {
		t.Fatalf("parse ../%s: %v", lockRel, err)
	}
	if got := lock.Packages["node_modules/retire"].Version; got != "5.3.0" {
		t.Errorf("../%s: node_modules/retire version = %q, want 5.3.0", lockRel, got)
	}
	for name, p := range lock.Packages {
		if name == "" {
			continue
		}
		if p.Integrity == "" {
			t.Errorf("../%s: %s has no integrity", lockRel, name)
		}
		if !strings.HasPrefix(p.Resolved, "https://registry.npmjs.org/") {
			t.Errorf("../%s: %s resolved %q is not from registry.npmjs.org", lockRel, name, p.Resolved)
		}
	}
}
