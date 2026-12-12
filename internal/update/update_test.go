package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests run the test binary itself as the "new program": started with
// -version and Q2A_FAKE_VERSION set, it prints the line a release build would.
func TestMain(m *testing.M) {
	if v := os.Getenv("Q2A_FAKE_VERSION"); v != "" && len(os.Args) > 1 && os.Args[1] == "-version" {
		if os.Getenv("Q2A_FAKE_HANG") != "" {
			time.Sleep(time.Minute)
		}
		fmt.Printf("quick2api %s (commit 0123456789ab, fake)\n", v)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v1.2.3", "v1.2.3", 0, true},
		{"v1.2.3", "v1.2.4", -1, true},
		{"v1.10.0", "v1.9.9", 1, true},
		{"v2.0.0", "v1.99.99", 1, true},
		{"v1.2.3-rc1", "v1.2.3", -1, true},
		{"v1.2.3", "v1.2.3-rc1", 1, true},
		{"v1.2.3-rc1", "v1.2.3-rc2", -1, true},
		{"v1.2.3-rc.2", "v1.2.3-rc.10", -1, true},
		{"v1.2.3-1", "v1.2.3-alpha", -1, true},
		{"v1.2.3-rc", "v1.2.3-rc.1", -1, true},
		{"v1.2.3+meta", "v1.2.3", 0, true},
		{"dev", "v1.2.3", 0, false},
		{"staging", "v1.2.3", 0, false},
		{"v0.0.0-20261201143216-438f39269725+dirty", "v1.0.0", -1, true}, // parses; callers ignore it as a pseudo-version via the dev rule
		{"1.2.3", "v1.2.3", 0, false},
		{"v01.2.3", "v1.2.3", 0, false},
		{"", "v1.2.3", 0, false},
	}
	for _, c := range cases {
		got, ok := CompareVersions(c.a, c.b)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("CompareVersions(%q, %q) = %d, %v; want %d, %v", c.a, c.b, got, ok, c.want, c.ok)
		}
	}
}

// A program that does not answer in time is reported as that, not as a crash:
// on Windows a process killed for the timeout exits with the same status 1 as
// one that failed by itself.
func TestRunVersionReportsATimeout(t *testing.T) {
	t.Setenv("Q2A_FAKE_VERSION", "v1.2.3")
	t.Setenv("Q2A_FAKE_HANG", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err := runVersion(ctx, os.Args[0], "v1.2.3")
	if !errors.Is(err, ErrVerify) || !strings.Contains(err.Error(), "did not answer in time") {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("the hung program was not stopped: %s", took)
	}

	t.Setenv("Q2A_FAKE_HANG", "")
	if err := runVersion(context.Background(), os.Args[0], "v1.2.3"); err != nil {
		t.Fatalf("an answering program must pass: %v", err)
	}
	if err := runVersion(context.Background(), os.Args[0], "v9.9.9"); err == nil || strings.Contains(err.Error(), "in time") {
		t.Fatalf("another version is a version error, not a timeout: %v", err)
	}
}

// release is a fake GitHub serving one release and its files.
type release struct {
	t      *testing.T
	srv    *httptest.Server
	tag    string
	files  map[string][]byte // asset name -> content
	api    func(w http.ResponseWriter, r *http.Request)
	counts map[string]int
}

func newRelease(t *testing.T, tag, goos, goarch string, program []byte) *release {
	t.Helper()
	r := &release{t: t, tag: tag, files: map[string][]byte{}, counts: map[string]int{}}
	pkg := PackageName(tag, goos, goarch)
	bin := "quick2api"
	if goos == "windows" {
		bin += ".exe"
	}
	r.files[pkg] = packBinary(t, pkg, bin, program)
	sum := sha256.Sum256(r.files[pkg])
	r.files["SHA256SUMS"] = []byte(hex.EncodeToString(sum[:]) + "  " + pkg + "\n")
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.counts[req.URL.Path]++
		if r.api != nil && strings.HasPrefix(req.URL.Path, "/repos/") {
			r.api(w, req)
			return
		}
		if strings.HasPrefix(req.URL.Path, "/repos/") {
			r.serveAPI(w)
			return
		}
		name := filepath.Base(req.URL.Path)
		data, ok := r.files[name]
		if !ok {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *release) serveAPI(w http.ResponseWriter) {
	type asset struct {
		Name string `json:"name"`
		Size int    `json:"size"`
		URL  string `json:"browser_download_url"`
	}
	var assets []asset
	for name, data := range r.files {
		assets = append(assets, asset{Name: name, Size: len(data), URL: r.srv.URL + "/dl/" + name})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tag_name": r.tag, "name": "Release " + r.tag, "html_url": "https://example.test/release",
		"body": "notes", "published_at": "2026-12-01T00:00:00Z", "assets": assets,
	})
}

func (r *release) updater(goos, goarch string) *Updater {
	return &Updater{Repo: "o/r", APIBase: r.srv.URL, Client: r.srv.Client(), UserAgent: "test", GOOS: goos, GOARCH: goarch}
}

func packBinary(t *testing.T, pkg, bin string, program []byte) []byte {
	t.Helper()
	dir := strings.TrimSuffix(strings.TrimSuffix(pkg, ".tar.gz"), ".zip")
	var out bytes.Buffer
	if strings.HasSuffix(pkg, ".zip") {
		zw := zip.NewWriter(&out)
		w, _ := zw.Create(dir + "/README.md")
		_, _ = w.Write([]byte("readme"))
		w, _ = zw.Create(dir + "/" + bin)
		_, _ = w.Write(program)
		_ = zw.Close()
		return out.Bytes()
	}
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		data []byte
	}{{dir + "/README.md", []byte("readme")}, {dir + "/" + bin, program}} {
		_ = tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(f.data)
	}
	_ = tw.Close()
	_ = gz.Close()
	return out.Bytes()
}

// thisProgram is a real executable that answers -version.
func thisProgram(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func installedExe(t *testing.T, name string) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(exe, []byte("old program"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestLatestReadsTheRelease(t *testing.T) {
	r := newRelease(t, "v1.2.3", "linux", "amd64", []byte("x"))
	got, err := r.updater("linux", "amd64").Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Tag != "v1.2.3" || got.URL != "https://example.test/release" || got.Notes != "notes" || len(got.Assets) != 2 {
		t.Fatalf("release = %+v", got)
	}
	if !r.updater("linux", "amd64").Has(got) || r.updater("windows", "arm64").Has(got) {
		t.Fatal("Has must say whether this platform's package is there")
	}
	if r.counts["/repos/o/r/releases/latest"] != 1 {
		t.Fatalf("one API call expected, got %v", r.counts)
	}
}

func TestLatestRefusesWhatItShouldNotInstall(t *testing.T) {
	cases := map[string]struct {
		handler func(w http.ResponseWriter, r *http.Request)
		want    error
	}{
		"no release yet": {func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/o/r" {
				_, _ = w.Write([]byte(`{"full_name":"o/r"}`))
				return
			}
			http.NotFound(w, r)
		}, ErrNoRelease},
		// GitHub answers 404 for the repository too when it hides it.
		"a private or missing repository": {func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, ErrRepoUnreachable},
		"rate limited while asking for the repository": {func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/o/r" {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			http.NotFound(w, r)
		}, ErrRateLimited},
		"a draft": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"tag_name":"v1.0.0","draft":true}`))
		}, ErrNoRelease},
		"a pre-release": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"tag_name":"v1.0.0","prerelease":true}`))
		}, ErrNoRelease},
		"rate limited": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
		}, ErrRateLimited},
		"too many requests": {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, ErrRateLimited},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRelease(t, "v1.0.0", "linux", "amd64", []byte("x"))
			r.api = c.handler
			if _, err := r.updater("linux", "amd64").Latest(context.Background()); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
	t.Run("a tag that is not v1.2.3", func(t *testing.T) {
		r := newRelease(t, "nightly", "linux", "amd64", []byte("x"))
		if _, err := r.updater("linux", "amd64").Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "nightly") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("server error", func(t *testing.T) {
		r := newRelease(t, "v1.0.0", "linux", "amd64", []byte("x"))
		r.api = func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", http.StatusBadGateway) }
		if _, err := r.updater("linux", "amd64").Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "502") {
			t.Fatalf("err = %v", err)
		}
	})
}

// A release's file lands next to the program as <name>.new, checked and run,
// for both archive formats.
func TestStageDownloadsChecksAndWritesNextToTheProgram(t *testing.T) {
	for _, c := range []struct{ goos, goarch, exeName, staged string }{
		{"linux", "amd64", "quick2api", "quick2api.new"},
		{"darwin", "arm64", "quick2api", "quick2api.new"},
		{"windows", "amd64", "quick2api.exe", "quick2api.new.exe"},
	} {
		t.Run(c.goos+"/"+c.goarch, func(t *testing.T) {
			t.Setenv("Q2A_FAKE_VERSION", "v1.2.3")
			program := thisProgram(t)
			r := newRelease(t, "v1.2.3", c.goos, c.goarch, program)
			exe := installedExe(t, c.exeName)
			u := r.updater(c.goos, c.goarch)
			rel, err := u.Latest(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			staged, err := u.Stage(context.Background(), rel, exe)
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Base(staged) != c.staged || filepath.Dir(staged) != filepath.Dir(exe) {
				t.Fatalf("staged at %s, want %s next to %s", staged, c.staged, exe)
			}
			if got, _ := os.ReadFile(staged); !bytes.Equal(got, program) {
				t.Fatal("the staged file must be the packaged program, byte for byte")
			}
			if got, _ := os.ReadFile(exe); string(got) != "old program" {
				t.Fatal("staging must not touch the installed program")
			}
		})
	}
}

func TestStageRefusesWhatDoesNotCheckOut(t *testing.T) {
	t.Setenv("Q2A_FAKE_VERSION", "v1.2.3")
	program := thisProgram(t)
	stage := func(t *testing.T, r *release, mutate func(u *Updater)) (string, error) {
		t.Helper()
		exe := installedExe(t, "quick2api")
		u := r.updater("linux", "amd64")
		if mutate != nil {
			mutate(u)
		}
		rel, err := u.Latest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = u.Stage(context.Background(), rel, exe)
		entries, _ := os.ReadDir(filepath.Dir(exe))
		var left []string
		for _, e := range entries {
			if e.Name() != "quick2api" {
				left = append(left, e.Name())
			}
		}
		return strings.Join(left, ","), err
	}

	t.Run("a download that was tampered with", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "linux", "amd64", program)
		pkg := PackageName("v1.2.3", "linux", "amd64")
		r.files[pkg] = append(r.files[pkg], 0)
		left, err := stage(t, r, nil)
		if !errors.Is(err, ErrChecksum) || left != "" {
			t.Fatalf("err = %v, files left = %q", err, left)
		}
	})
	t.Run("SHA256SUMS without the package", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "linux", "amd64", program)
		r.files["SHA256SUMS"] = []byte(strings.Repeat("a", 64) + "  something_else.tar.gz\n")
		if _, err := stage(t, r, nil); !errors.Is(err, ErrChecksum) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a release for other platforms only", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "windows", "amd64", program)
		if _, err := stage(t, r, nil); !errors.Is(err, ErrNoPackage) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a program that reports another version", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "linux", "amd64", program)
		t.Setenv("Q2A_FAKE_VERSION", "dev")
		left, err := stage(t, r, nil)
		if !errors.Is(err, ErrVerify) || left != "" {
			t.Fatalf("err = %v, files left = %q", err, left)
		}
	})
	t.Run("a program that does not run", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "linux", "amd64", []byte("this is not an executable"))
		left, err := stage(t, r, nil)
		if !errors.Is(err, ErrVerify) || left != "" {
			t.Fatalf("err = %v, files left = %q", err, left)
		}
	})
	t.Run("a package that lacks the program at its path", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "linux", "amd64", program)
		pkg := PackageName("v1.2.3", "linux", "amd64")
		// The program under another directory, and a path-escape entry.
		var out bytes.Buffer
		gz := gzip.NewWriter(&out)
		tw := tar.NewWriter(gz)
		for _, name := range []string{"quick2api", "other/quick2api", "../quick2api", pkg[:len(pkg)-len(".tar.gz")] + "/../quick2api"} {
			_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(program)), Typeflag: tar.TypeReg})
			_, _ = tw.Write(program)
		}
		_ = tw.Close()
		_ = gz.Close()
		r.files[pkg] = out.Bytes()
		sum := sha256.Sum256(r.files[pkg])
		r.files["SHA256SUMS"] = []byte(hex.EncodeToString(sum[:]) + "  " + pkg + "\n")
		left, err := stage(t, r, nil)
		if !errors.Is(err, ErrNoPackage) || left != "" {
			t.Fatalf("only the exact entry may be used: err = %v, files left = %q", err, left)
		}
	})
	t.Run("a download that is too large", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "linux", "amd64", program)
		_, err := stage(t, r, func(u *Updater) { u.maxArchive = 1024 })
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a program that is too large", func(t *testing.T) {
		r := newRelease(t, "v1.2.3", "linux", "amd64", program)
		left, err := stage(t, r, func(u *Updater) { u.maxBinary = 1024 })
		if err == nil || !strings.Contains(err.Error(), "larger than") || left != "" {
			t.Fatalf("err = %v, files left = %q", err, left)
		}
	})
}

// Only the release's own files are downloaded.
func TestStageRefusesDownloadsFromElsewhere(t *testing.T) {
	t.Setenv("Q2A_FAKE_VERSION", "v1.2.3")
	r := newRelease(t, "v1.2.3", "linux", "amd64", thisProgram(t))
	u := r.updater("linux", "amd64")
	rel, err := u.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i := range rel.Assets {
		rel.Assets[i].URL = "http://evil.example.test/" + rel.Assets[i].Name
	}
	if _, err := u.Stage(context.Background(), rel, installedExe(t, "quick2api")); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("err = %v", err)
	}

	gh := &Updater{Repo: "Jinxuans/AWS-Quick2API", APIBase: DefaultAPIBase}
	for raw, ok := range map[string]bool{
		"https://github.com/Jinxuans/AWS-Quick2API/releases/download/v1.0.0/x.tar.gz": true,
		"https://github.com/Other/Repo/releases/download/v1.0.0/x.tar.gz":             false,
		"https://github.com/Jinxuans/AWS-Quick2API/raw/main/x":                        false,
		"http://github.com/Jinxuans/AWS-Quick2API/releases/download/v1.0.0/x":         false,
		"https://evil.example/Jinxuans/AWS-Quick2API/releases/download/v1.0.0/x":      false,
		"https://api.github.com/Jinxuans/AWS-Quick2API/releases/download/v1.0.0/x":    false,
	} {
		if err := gh.allowedAsset(raw); (err == nil) != ok {
			t.Errorf("allowedAsset(%q) = %v, want ok=%v", raw, err, ok)
		}
	}
}

func TestNewReadsTheEnvironmentOnly(t *testing.T) {
	t.Setenv(EnvRepo, "")
	t.Setenv(EnvAPIBase, "")
	u, err := New(nil, "ua", "linux", "amd64")
	if err != nil || u.Repo != DefaultRepo || u.APIBase != DefaultAPIBase {
		t.Fatalf("defaults: %+v %v", u, err)
	}
	t.Setenv(EnvRepo, "me/fork")
	t.Setenv(EnvAPIBase, "https://ghe.example.test/api/v3/")
	u, err = New(nil, "ua", "linux", "amd64")
	if err != nil || u.Repo != "me/fork" || u.APIBase != "https://ghe.example.test/api/v3" {
		t.Fatalf("overrides: %+v %v", u, err)
	}
	for _, bad := range []string{"no-slash", "a/b/c", "../x", "a b/c"} {
		t.Setenv(EnvRepo, bad)
		if _, err := New(nil, "ua", "linux", "amd64"); err == nil {
			t.Errorf("repo %q must be refused", bad)
		}
	}
	t.Setenv(EnvRepo, "me/fork")
	for _, bad := range []string{"ftp://x", "not a url", "https://"} {
		t.Setenv(EnvAPIBase, bad)
		if _, err := New(nil, "ua", "linux", "amd64"); err == nil {
			t.Errorf("api address %q must be refused", bad)
		}
	}
}

func TestInstallKeepsThePreviousProgramAndRollbackRestoresIt(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "quick2api")
	staged := sibling(exe, ".new")
	for path, content := range map[string]string{exe: "v1", staged: "v2"} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := Install(exe, staged); err != nil {
		t.Fatal(err)
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	if read(exe) != "v2" || read(Previous(exe)) != "v1" {
		t.Fatalf("after install: exe=%q prev=%q", read(exe), read(Previous(exe)))
	}
	if _, err := os.Stat(staged); err == nil {
		t.Fatal("the staged file must be gone after install")
	}

	// A second update keeps only the latest previous program.
	if err := os.WriteFile(staged, []byte("v3"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Install(exe, staged); err != nil || read(exe) != "v3" || read(Previous(exe)) != "v2" {
		t.Fatalf("second install: %v exe=%q prev=%q", err, read(exe), read(Previous(exe)))
	}

	if err := Rollback(exe); err != nil || read(exe) != "v2" {
		t.Fatalf("rollback: %v exe=%q", err, read(exe))
	}
	if _, err := os.Stat(Previous(exe)); err == nil {
		t.Fatal("rollback consumes the previous program")
	}
	if err := Rollback(exe); err == nil || !strings.Contains(err.Error(), "no previous") {
		t.Fatalf("a second rollback has nothing to restore: %v", err)
	}
}

// A failed install puts the old program back.
func TestInstallPutsTheOldProgramBackOnFailure(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "quick2api")
	if err := os.WriteFile(exe, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Install(exe, filepath.Join(dir, "missing.new")); err == nil {
		t.Fatal("installing a file that is not there must fail")
	}
	if got, _ := os.ReadFile(exe); string(got) != "v1" {
		t.Fatalf("the old program must be back, got %q", got)
	}
}

func TestSiblingNames(t *testing.T) {
	for in, want := range map[string]string{
		"/srv/app/quick2api":     "/srv/app/quick2api.new",
		"/srv/app/quick2api.exe": "/srv/app/quick2api.new.exe",
		"/srv/app/q2a-linux":     "/srv/app/q2a-linux.new",
	} {
		if got := sibling(in, ".new"); got != want {
			t.Errorf("sibling(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckWritableSaysWhy(t *testing.T) {
	exe := installedExe(t, "quick2api")
	if err := CheckWritable(exe); err != nil {
		t.Fatalf("a writable directory: %v", err)
	}
	if err := CheckWritable(filepath.Join(t.TempDir(), "missing", "quick2api")); err == nil || !strings.Contains(err.Error(), "cannot write next to the program") {
		t.Fatalf("err = %v", err)
	}
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if len(entries) != 1 {
		t.Fatalf("the check must leave nothing behind: %v", entries)
	}
}
