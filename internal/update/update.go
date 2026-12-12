// Package update replaces the running program with a newer GitHub release.
//
// A Go program is one file, so nothing is swapped while it runs: the new file
// is downloaded, checked against the release's SHA256SUMS, unpacked, run once
// with -version to prove it is the build that was asked for, and renamed over
// the old one (which is kept as <name>.prev). The caller then restarts.
//
// This lets whoever can publish a release run code where the program runs, so
// the repository is fixed (QUICK2API_UPDATE_REPO overrides it from the
// environment only, never from the console), only stable tags are installed,
// and every download must come from that repository's own release.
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
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultRepo and DefaultAPIBase say where releases come from.
	DefaultRepo    = "Jinxuans/AWS-Quick2API"
	DefaultAPIBase = "https://api.github.com"

	// EnvRepo and EnvAPIBase override them, for a fork or a mirror. They are
	// read from the environment only.
	EnvRepo    = "QUICK2API_UPDATE_REPO"
	EnvAPIBase = "QUICK2API_UPDATE_API_URL"

	maxAPIBody  = 4 << 20
	maxSums     = 64 << 10
	maxArchive  = 128 << 20
	maxBinary   = 256 << 20
	verifyLimit = 30 * time.Second
)

var (
	// ErrNoRelease is a repository with no published stable release.
	ErrNoRelease = errors.New("the repository has no published release yet")
	// ErrRepoUnreachable is a repository GitHub does not show without
	// signing in: it is private, renamed or deleted.
	ErrRepoUnreachable = errors.New("GitHub does not show the release repository: it is private, renamed or deleted")
	// ErrRateLimited is GitHub refusing anonymous requests for a while.
	ErrRateLimited = errors.New("GitHub's request limit is reached; try again later")
	// ErrNoPackage is a release that lacks the files this platform needs.
	ErrNoPackage = errors.New("the release has no package for this platform")
	// ErrChecksum is a download that does not match the release's SHA256SUMS.
	ErrChecksum = errors.New("the download does not match SHA256SUMS")
	// ErrVerify is a new program that does not report the expected version.
	ErrVerify = errors.New("the new program does not report the expected version")
)

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Asset is one file attached to a release.
type Asset struct {
	Name string
	URL  string
	Size int64
}

// Release is a published GitHub release.
type Release struct {
	Tag         string
	Name        string
	URL         string
	Notes       string
	PublishedAt time.Time
	Assets      []Asset
}

func (r *Release) asset(name string) *Asset {
	for i := range r.Assets {
		if r.Assets[i].Name == name {
			return &r.Assets[i]
		}
	}
	return nil
}

// Updater talks to one repository's releases.
type Updater struct {
	Repo      string
	APIBase   string
	Client    *http.Client
	UserAgent string
	GOOS      string
	GOARCH    string

	// Verify runs the staged program and checks its version. Nil runs it for
	// real; tests of callers replace it.
	Verify func(ctx context.Context, program, tag string) error

	maxArchive int64
	maxBinary  int64
}

// New builds an Updater for this platform, reading the repository and API
// address from the environment when set.
func New(client *http.Client, userAgent, goos, goarch string) (*Updater, error) {
	u := &Updater{
		Repo: DefaultRepo, APIBase: DefaultAPIBase, Client: client,
		UserAgent: userAgent, GOOS: goos, GOARCH: goarch,
	}
	if v := strings.TrimSpace(os.Getenv(EnvRepo)); v != "" {
		u.Repo = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvAPIBase)); v != "" {
		u.APIBase = v
	}
	if !validRepo(u.Repo) {
		return nil, fmt.Errorf("%s must look like owner/name, got %q", EnvRepo, u.Repo)
	}
	base, err := url.Parse(u.APIBase)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return nil, fmt.Errorf("%s must be an http(s) address, got %q", EnvAPIBase, u.APIBase)
	}
	u.APIBase = strings.TrimRight(u.APIBase, "/")
	return u, nil
}

// validRepo accepts owner/name with GitHub's characters, and neither part may
// be "." or "..": the name is put into a request path.
func validRepo(repo string) bool {
	if !repoPattern.MatchString(repo) {
		return false
	}
	for _, part := range strings.Split(repo, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (u *Updater) archiveLimit() int64 {
	if u.maxArchive > 0 {
		return u.maxArchive
	}
	return maxArchive
}

func (u *Updater) binaryLimit() int64 {
	if u.maxBinary > 0 {
		return u.maxBinary
	}
	return maxBinary
}

func (u *Updater) get(ctx context.Context, rawURL, accept string, limit int64) ([]byte, int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", u.UserAgent)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := u.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, resp.StatusCode, resp.Header, err
	}
	if int64(len(body)) > limit {
		return nil, resp.StatusCode, resp.Header, fmt.Errorf("the response is larger than %d bytes", limit)
	}
	return body, resp.StatusCode, resp.Header, nil
}

// Latest is the newest published stable release. Drafts and pre-releases are
// never offered.
func (u *Updater) Latest(ctx context.Context) (*Release, error) {
	body, status, header, err := u.get(ctx, u.APIBase+"/repos/"+u.Repo+"/releases/latest", "application/vnd.github+json", maxAPIBody)
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusNotFound:
		return nil, u.noLatest(ctx)
	case rateLimited(status, header):
		return nil, ErrRateLimited
	case status != http.StatusOK:
		return nil, fmt.Errorf("GitHub answered %d: %s", status, truncate(string(body), 200))
	}
	var raw struct {
		TagName     string    `json:"tag_name"`
		Name        string    `json:"name"`
		HTMLURL     string    `json:"html_url"`
		Body        string    `json:"body"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
		Assets      []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("unreadable release from GitHub: %w", err)
	}
	if raw.Draft || raw.Prerelease {
		return nil, ErrNoRelease
	}
	if !stableTag.MatchString(raw.TagName) {
		return nil, fmt.Errorf("the latest release is tagged %q, not like v1.2.3", raw.TagName)
	}
	rel := &Release{Tag: raw.TagName, Name: raw.Name, URL: raw.HTMLURL, Notes: raw.Body, PublishedAt: raw.PublishedAt}
	for _, a := range raw.Assets {
		rel.Assets = append(rel.Assets, Asset{Name: a.Name, URL: a.URL, Size: a.Size})
	}
	return rel, nil
}

// noLatest says why GitHub has no latest release to show. It answers 404 for
// a repository it hides as well as for one without a release, so the
// repository itself is asked.
func (u *Updater) noLatest(ctx context.Context) error {
	_, status, header, err := u.get(ctx, u.APIBase+"/repos/"+u.Repo, "application/vnd.github+json", maxAPIBody)
	switch {
	case err != nil:
		return err
	case status == http.StatusNotFound:
		return ErrRepoUnreachable
	case rateLimited(status, header):
		return ErrRateLimited
	}
	return ErrNoRelease
}

// rateLimited reports GitHub refusing anonymous requests for a while.
func rateLimited(status int, header http.Header) bool {
	return status == http.StatusTooManyRequests || (status == http.StatusForbidden && header.Get("X-RateLimit-Remaining") == "0")
}

// Has reports whether the release carries the files this platform needs.
func (u *Updater) Has(rel *Release) bool {
	return rel.asset(PackageName(rel.Tag, u.GOOS, u.GOARCH)) != nil && rel.asset("SHA256SUMS") != nil
}

// allowedAsset refuses a download address that is not the release's own: with
// GitHub that is github.com/<repo>/releases/download/, with another API
// address the same host over the same kind of connection.
func (u *Updater) allowedAsset(raw string) error {
	asset, err := url.Parse(raw)
	if err != nil || asset.Host == "" {
		return fmt.Errorf("invalid download address %q", raw)
	}
	base, _ := url.Parse(u.APIBase)
	if base.Scheme == "https" && asset.Scheme != "https" {
		return fmt.Errorf("refusing a download over %s", asset.Scheme)
	}
	if base.Host == "api.github.com" {
		if asset.Host != "github.com" || !strings.HasPrefix(asset.Path, "/"+u.Repo+"/releases/download/") {
			return fmt.Errorf("refusing a download from outside the release: %s", asset.Host)
		}
		return nil
	}
	if asset.Host != base.Host {
		return fmt.Errorf("refusing a download from %s, not %s", asset.Host, base.Host)
	}
	return nil
}

func (u *Updater) fetchAsset(ctx context.Context, a *Asset, limit int64) ([]byte, error) {
	if err := u.allowedAsset(a.URL); err != nil {
		return nil, err
	}
	body, status, _, err := u.get(ctx, a.URL, "application/octet-stream", limit)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", a.Name, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", a.Name, status)
	}
	return body, nil
}

// Stage downloads the release for this platform, checks it and leaves the new
// program next to exe as <name>.new. It returns that path. Nothing is
// replaced yet.
func (u *Updater) Stage(ctx context.Context, rel *Release, exe string) (string, error) {
	pkg := PackageName(rel.Tag, u.GOOS, u.GOARCH)
	archive, sums := rel.asset(pkg), rel.asset("SHA256SUMS")
	if archive == nil || sums == nil {
		return "", fmt.Errorf("%w: needs %s and SHA256SUMS", ErrNoPackage, pkg)
	}
	if err := CheckWritable(exe); err != nil {
		return "", err
	}
	sumsData, err := u.fetchAsset(ctx, sums, maxSums)
	if err != nil {
		return "", err
	}
	want, ok := lookupSum(sumsData, pkg)
	if !ok {
		return "", fmt.Errorf("%w: SHA256SUMS has no line for %s", ErrChecksum, pkg)
	}
	data, err := u.fetchAsset(ctx, archive, u.archiveLimit())
	if err != nil {
		return "", err
	}
	got := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(got[:]), want) {
		return "", fmt.Errorf("%w: %s", ErrChecksum, pkg)
	}

	bin := "quick2api"
	if u.GOOS == "windows" {
		bin += ".exe"
	}
	entry := strings.TrimSuffix(strings.TrimSuffix(pkg, ".tar.gz"), ".zip") + "/" + bin
	staged := sibling(exe, ".new")
	if err := u.extract(data, pkg, entry, staged); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	verify := u.Verify
	if verify == nil {
		verify = runVersion
	}
	if err := verify(ctx, staged, rel.Tag); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	return staged, nil
}

// lookupSum finds a file's hash in sha256sum output ("<hex>  <name>").
func lookupSum(sums []byte, name string) (string, bool) {
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name && len(fields[0]) == 64 {
			return fields[0], true
		}
	}
	return "", false
}

// extract writes the one entry the package must hold, by its exact path, to
// dest. Nothing else in the archive is read, and no archive path is ever used
// to name a file on disk.
func (u *Updater) extract(data []byte, pkg, entry, dest string) error {
	var src io.Reader
	switch {
	case strings.HasSuffix(pkg, ".zip"):
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return fmt.Errorf("unreadable package: %w", err)
		}
		for _, f := range zr.File {
			if path.Clean(f.Name) != entry || f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return fmt.Errorf("unreadable package: %w", err)
			}
			defer rc.Close()
			src = rc
			break
		}
	default:
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("unreadable package: %w", err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("unreadable package: %w", err)
			}
			if hdr.Typeflag == tar.TypeReg && path.Clean(hdr.Name) == entry {
				src = tr
				break
			}
		}
	}
	if src == nil {
		return fmt.Errorf("%w: %s holds no %s", ErrNoPackage, pkg, entry)
	}
	limit := u.binaryLimit()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(src, limit+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("the program in %s is larger than %d bytes", pkg, limit)
	}
	if n == 0 {
		return fmt.Errorf("the program in %s is empty", pkg)
	}
	return os.Chmod(dest, 0o755)
}

// runVersion runs program -version and checks it names tag. A mistyped build
// flag would otherwise install a program that calls itself "dev". The limit
// is generous because a program written a moment ago can be slow to start
// the first time (antivirus scans it on Windows); a timeout is reported as
// one, since the process killed for it looks like any other exit.
func runVersion(ctx context.Context, program, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, verifyLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, program, "-version").Output()
	if ctx.Err() != nil {
		return fmt.Errorf("%w: it did not answer in time; the server may be overloaded, try again", ErrVerify)
	}
	if err != nil {
		return fmt.Errorf("%w: it did not run: %v", ErrVerify, err)
	}
	line := strings.TrimSpace(string(out))
	if !strings.HasPrefix(line, "quick2api "+tag+" (") {
		return fmt.Errorf("%w: wanted %s, it says %q", ErrVerify, tag, truncate(line, 120))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
