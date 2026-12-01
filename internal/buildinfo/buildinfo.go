// Package buildinfo says which build of the program is running. A release
// build gets its tag and commit from the linker:
//
//	go build -ldflags "-X quick2api/internal/buildinfo.Version=v1.2.3 -X quick2api/internal/buildinfo.Commit=<sha>"
//
// A build from source has neither, so it falls back to what the Go toolchain
// recorded in the binary: the module version for "go install pkg@v1.2.3" and
// the commit for a build inside a git checkout.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Version and Commit are set at link time; see the package comment.
var (
	Version = "dev"
	Commit  = ""
)

// shortCommit is how many characters of a commit hash are shown.
const shortCommit = 12

// Info describes one build.
type Info struct {
	Version  string
	Commit   string // full hash, "" when unknown
	Modified bool   // built from a checkout with uncommitted changes
	Go       string
	OS       string
	Arch     string
}

// Get describes the running program.
func Get() Info {
	build, _ := debug.ReadBuildInfo()
	return resolve(Version, Commit, build)
}

// resolve merges the linker-set values with the toolchain's record of the
// build. The linker's values win.
//
// A build inside a git checkout is "dev" with its commit: since Go 1.24 such a
// build also carries a pseudo-version like v0.0.0-20261201143216-438f39269725
// as its module version, which only repeats the commit. The module version is
// used for what has no git record, "go install pkg@v1.2.3".
func resolve(version, commit string, build *debug.BuildInfo) Info {
	if version == "" {
		version = "dev"
	}
	info := Info{Version: version, Commit: commit, Go: runtime.Version(), OS: runtime.GOOS, Arch: runtime.GOARCH}
	if build == nil {
		return info
	}
	vcs := false
	for _, setting := range build.Settings {
		switch setting.Key {
		case "vcs.revision":
			vcs = true
			if info.Commit == "" {
				info.Commit = setting.Value
			}
		case "vcs.modified":
			info.Modified = setting.Value == "true"
		}
	}
	if info.Version == "dev" && !vcs {
		if v := build.Main.Version; v != "" && v != "(devel)" {
			info.Version = v
		}
	}
	return info
}

// ShortCommit is the commit as shown to people, "" when unknown.
func (i Info) ShortCommit() string {
	if len(i.Commit) > shortCommit {
		return i.Commit[:shortCommit]
	}
	return i.Commit
}

// String is the one line "-version" prints, e.g.
// "quick2api v1.2.3 (commit 0123456789ab, go1.22.12 linux/amd64)".
func (i Info) String() string {
	details := make([]string, 0, 2)
	if commit := i.ShortCommit(); commit != "" {
		if i.Modified {
			commit += "+dirty"
		}
		details = append(details, "commit "+commit)
	}
	details = append(details, fmt.Sprintf("%s %s/%s", i.Go, i.OS, i.Arch))
	return fmt.Sprintf("quick2api %s (%s)", i.Version, strings.Join(details, ", "))
}
