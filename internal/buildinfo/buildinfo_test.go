package buildinfo

import (
	"runtime/debug"
	"strings"
	"testing"
)

func settings(kv ...string) []debug.BuildSetting {
	var out []debug.BuildSetting
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, debug.BuildSetting{Key: kv[i], Value: kv[i+1]})
	}
	return out
}

// A release build says exactly what the linker was told, whatever the
// toolchain recorded.
func TestResolveLinkerValuesWin(t *testing.T) {
	build := &debug.BuildInfo{
		Main:     debug.Module{Version: "v0.0.1"},
		Settings: settings("vcs.revision", "ffffffffffffffffffffffff", "vcs.modified", "false"),
	}
	info := resolve("v1.2.3", "0123456789abcdef0123456789abcdef01234567", build)
	if info.Version != "v1.2.3" || info.Commit != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("linker values must win: %+v", info)
	}
	if got := info.String(); !strings.HasPrefix(got, "quick2api v1.2.3 (commit 0123456789ab, go") {
		t.Fatalf("String() = %q", got)
	}
}

// A build from a checkout reports the commit Go recorded, and marks a dirty tree.
func TestResolveFallsBackToVCSRecord(t *testing.T) {
	build := &debug.BuildInfo{
		Main:     debug.Module{Version: "(devel)"},
		Settings: settings("vcs.revision", "abcdef0123456789abcdef0123456789abcdef01", "vcs.modified", "true"),
	}
	info := resolve("dev", "", build)
	if info.Version != "dev" || info.Commit != "abcdef0123456789abcdef0123456789abcdef01" || !info.Modified {
		t.Fatalf("resolve: %+v", info)
	}
	if got := info.String(); !strings.Contains(got, "quick2api dev (commit abcdef012345+dirty, ") {
		t.Fatalf("String() = %q", got)
	}
}

// Go 1.24+ gives a build inside a checkout a pseudo-version as its module
// version. It only repeats the commit, so the build stays "dev".
func TestResolveIgnoresPseudoVersionOfACheckoutBuild(t *testing.T) {
	build := &debug.BuildInfo{
		Main:     debug.Module{Version: "v0.0.0-20261201143216-438f39269725+dirty"},
		Settings: settings("vcs.revision", "438f39269725aaaaaaaaaaaaaaaaaaaaaaaaaaaa", "vcs.modified", "true"),
	}
	info := resolve("dev", "", build)
	if info.Version != "dev" {
		t.Fatalf("a checkout build is dev, got %q", info.Version)
	}
	if got := info.String(); !strings.HasPrefix(got, "quick2api dev (commit 438f39269725+dirty, ") {
		t.Fatalf("String() = %q", got)
	}
}

// "go install pkg@v1.2.3" records the module version and nothing else.
func TestResolveUsesModuleVersionWhenNotInjected(t *testing.T) {
	info := resolve("dev", "", &debug.BuildInfo{Main: debug.Module{Version: "v1.4.0"}})
	if info.Version != "v1.4.0" || info.Commit != "" {
		t.Fatalf("resolve: %+v", info)
	}
	if got := info.String(); strings.Contains(got, "commit") || !strings.HasPrefix(got, "quick2api v1.4.0 (go") {
		t.Fatalf("a build with no commit must not print one: %q", got)
	}
}

// No build record at all, or an empty version, still gives a usable answer.
func TestResolveWithoutBuildInfo(t *testing.T) {
	for _, version := range []string{"", "dev"} {
		info := resolve(version, "", nil)
		if got := info.String(); !strings.HasPrefix(got, "quick2api dev (go") {
			t.Fatalf("version %q: String() = %q", version, got)
		}
	}
}

func TestShortCommit(t *testing.T) {
	for commit, want := range map[string]string{"": "", "abc": "abc", "0123456789ab": "0123456789ab", "0123456789abcdef": "0123456789ab"} {
		if got := (Info{Commit: commit}).ShortCommit(); got != want {
			t.Errorf("ShortCommit(%q) = %q, want %q", commit, got, want)
		}
	}
}
