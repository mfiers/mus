package cli

// `mus upgrade` mirrors pika's self-update flow:
//   - look up the latest (or named) release on Codeberg
//   - download the asset matching this binary's OS/ARCH into a temp file
//   - fetch the sibling .sig and verify it via internal/signing
//   - chmod +x and atomically swap into place
//
// Reference: /data/1/users/mark/pika/main.go (upgrade subcommand, ~L1054).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"codeberg.org/mfiers/mus/internal/signing"
	"github.com/spf13/cobra"
)

const (
	upgradeRepoOwner = "mfiers"
	upgradeRepoName  = "mus"
	upgradeAPI       = "https://codeberg.org/api/v1"

	// GitLab mirror (gitlab.kuleuven.be/bdslab/mus) — fast on the KUL network.
	// It is the PRIMARY download source; Codeberg is the fallback. The project
	// is public, so both the release API and the generic-package download work
	// without a token. Signature verification is identical whichever serves the
	// bytes, so the fallback is safe.
	upgradeGitLabAPI     = "https://gitlab.kuleuven.be/api/v4"
	upgradeGitLabProject = "bdslab%2Fmus" // URL-encoded path
)

type upgradeRelease struct {
	TagName string                `json:"tag_name"`
	Name    string                `json:"name"`
	Assets  []upgradeReleaseAsset `json:"assets"`
}

type upgradeReleaseAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// gitlabRelease is the subset of GitLab's GET /releases/:tag (and /releases)
// response mus reads. Asset links carry the generic-package download URLs that
// publish-gitlab.sh attached.
type gitlabRelease struct {
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	Assets  struct {
		Links []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"links"`
	} `json:"assets"`
}

// toUpgradeRelease normalises a GitLab release into the common shape so the rest
// of runUpgrade is source-agnostic.
func (g *gitlabRelease) toUpgradeRelease() *upgradeRelease {
	rel := &upgradeRelease{TagName: g.TagName, Name: g.Name}
	for _, l := range g.Assets.Links {
		rel.Assets = append(rel.Assets, upgradeReleaseAsset{Name: l.Name, URL: l.URL})
	}
	return rel
}

func newUpgradeCmd() *cobra.Command {
	var tag string
	var force bool
	var checkOnly bool
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "fetch the latest signed release from Codeberg and replace this binary",
		Long: "Downloads the binary matching this OS/architecture, verifies its ed25519\n" +
			"signature against the embedded pubkey (signing.PubkeyB64), then atomically\n" +
			"replaces the running mus binary.\n\n" +
			"The signing key is shared across this maintainer's projects (pika is the\n" +
			"signer). Unsigned releases or signature failures abort the upgrade.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpgrade(tag, force, checkOnly, cmd.Flags().Changed("verbose"))
		},
	}
	cmd.Flags().StringVar(&tag, "tag", "", "specific release tag to install (e.g. v0.1.0); default: latest")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "reinstall even if already on the target version")
	cmd.Flags().BoolVar(&checkOnly, "check", false, "report what's available; do not install")
	return cmd
}

func runUpgrade(tag string, force, checkOnly, verbose bool) error {
	assetName, err := upgradeAssetName()
	if err != nil {
		return err
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "Platform asset: %s\n", assetName)
	}

	rel, source, err := upgradeFetchRelease(tag, verbose)
	if err != nil {
		return fmt.Errorf("fetching release: %w", err)
	}

	fmt.Printf("Current: %s\n", Version)
	fmt.Printf("Target:  %s (via %s)\n", rel.TagName, source)

	if !force && versionEqual(Version, rel.TagName) {
		if checkOnly {
			fmt.Println("Already on the requested release.")
		} else {
			fmt.Println("Already on the requested release. Use --force to reinstall.")
		}
		return nil
	}

	if checkOnly {
		fmt.Println("Run 'mus upgrade' to install.")
		return nil
	}

	// find the asset
	var downloadURL, sigURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case assetName:
			downloadURL = a.URL
		case assetName + ".sig":
			sigURL = a.URL
		}
	}
	if downloadURL == "" {
		var names []string
		for _, a := range rel.Assets {
			names = append(names, a.Name)
		}
		return fmt.Errorf("release %s has no asset %q. Available: %s",
			rel.TagName, assetName, strings.Join(names, ", "))
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating self: %w", err)
	}
	self, err = filepath.EvalSymlinks(self)
	if err != nil {
		return fmt.Errorf("resolving self: %w", err)
	}
	dir := filepath.Dir(self)

	if info, err := os.Stat(self); err == nil {
		if info.Mode().Perm()&0o200 == 0 {
			return fmt.Errorf("%s is read-only — re-run with sudo or remove it manually", self)
		}
	}

	tmp, err := os.CreateTemp(dir, ".mus-upgrade-*")
	if err != nil {
		return fmt.Errorf("creating temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	// Note: fallback happens at release-metadata resolution (GitLab→Codeberg).
	// If the chosen source serves metadata but the asset download then fails,
	// mus errors out and the user re-runs — the retry re-resolves the source.
	fmt.Printf("Downloading %s\n", downloadURL)
	if err := upgradeDownload(downloadURL, tmpPath, verbose); err != nil {
		return fmt.Errorf("downloading: %w", err)
	}

	// Signature verification — refuses if the embedded pubkey is set and no
	// .sig was published, mirroring pika's policy.
	if err := signing.VerifyUpgrade(tmpPath, sigURL, verbose); err != nil {
		return fmt.Errorf("signature check failed: %w", err)
	}

	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return fmt.Errorf("chmod: %w", err)
	}
	if err := upgradeReplace(self, tmpPath); err != nil {
		return fmt.Errorf("replacing binary: %w", err)
	}
	// File renamed away — don't double-remove on defer.
	tmpPath = ""

	fmt.Printf("Installed %s at %s\n", rel.TagName, self)

	// Refresh bundled Claude skills, but only for users who actually
	// have Claude installed. Silent skip otherwise — see
	// InstallClaudeSkills docs for the no-crash contract.
	_ = InstallClaudeSkills(os.Stderr)
	return nil
}

func upgradeAssetName() (string, error) {
	// Names must match what `make build-all` produces in dist/.
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		return "mus-linux-amd64", nil
	case "linux/arm64":
		return "mus-linux-arm64", nil
	case "darwin/arm64":
		return "mus-darwin-arm64", nil
	case "windows/amd64":
		return "mus-windows-amd64.exe", nil
	default:
		return "", fmt.Errorf("no published binary for %s/%s — build from source",
			runtime.GOOS, runtime.GOARCH)
	}
}

// upgradeFetchRelease resolves the release metadata, preferring the GitLab
// mirror (fast on the KUL network) and falling back to Codeberg. The returned
// source string ("gitlab"/"codeberg") lets the caller report where the download
// will come from. verbose surfaces the fallback reason.
func upgradeFetchRelease(tag string, verbose bool) (*upgradeRelease, string, error) {
	if rel, err := upgradeFetchReleaseGitLab(tag); err == nil {
		return rel, "gitlab", nil
	} else if verbose {
		fmt.Fprintf(os.Stderr, "GitLab release lookup failed (%v) — falling back to Codeberg\n", err)
	}
	rel, err := upgradeFetchReleaseCodeberg(tag)
	if err != nil {
		return nil, "", err
	}
	return rel, "codeberg", nil
}

func upgradeFetchReleaseCodeberg(tag string) (*upgradeRelease, error) {
	var url string
	if tag == "" {
		url = fmt.Sprintf("%s/repos/%s/%s/releases/latest",
			upgradeAPI, upgradeRepoOwner, upgradeRepoName)
	} else {
		url = fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s",
			upgradeAPI, upgradeRepoOwner, upgradeRepoName, tag)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var rel upgradeRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	if rel.TagName == "" {
		return nil, fmt.Errorf("release response missing tag_name")
	}
	return &rel, nil
}

// upgradeFetchReleaseGitLab fetches a release from the GitLab mirror. For the
// latest release it reads /releases (GitLab returns them newest-first) and takes
// the first; for a specific tag it reads /releases/:tag. A release with no asset
// links is treated as a miss (so a release that exists on GitLab but wasn't
// mirrored with assets falls through to Codeberg).
func upgradeFetchReleaseGitLab(tag string) (*upgradeRelease, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	if tag == "" {
		url := fmt.Sprintf("%s/projects/%s/releases?per_page=1", upgradeGitLabAPI, upgradeGitLabProject)
		resp, err := client.Get(url)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		var rels []gitlabRelease
		if err := json.NewDecoder(resp.Body).Decode(&rels); err != nil {
			return nil, fmt.Errorf("decoding response: %w", err)
		}
		if len(rels) == 0 {
			return nil, fmt.Errorf("no releases on GitLab mirror")
		}
		rel := rels[0].toUpgradeRelease()
		if len(rel.Assets) == 0 {
			return nil, fmt.Errorf("latest GitLab release %s has no asset links", rel.TagName)
		}
		return rel, nil
	}
	url := fmt.Sprintf("%s/projects/%s/releases/%s", upgradeGitLabAPI, upgradeGitLabProject, tag)
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var g gitlabRelease
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	rel := g.toUpgradeRelease()
	if rel.TagName == "" {
		return nil, fmt.Errorf("GitLab release response missing tag_name")
	}
	if len(rel.Assets) == 0 {
		return nil, fmt.Errorf("GitLab release %s has no asset links", rel.TagName)
	}
	return rel, nil
}

// Download tuning. The old code used a single 120s Client.Timeout, which
// is a TOTAL deadline over the whole request INCLUDING reading the body —
// so a large binary over a slow-but-healthy link (common on HPC login
// nodes behind a throttling proxy) aborts mid-stream with an opaque
// "context deadline exceeded". We replace that with:
//   - a connect/TLS/response-header timeout (fail fast on a dead host),
//   - a STALL timeout that only fires when NO bytes arrive for a while
//     (a download that keeps making progress is never killed), and
//   - a generous overall backstop so a trickle can't hang forever.
// Package vars (not consts) so tests can shrink them; production values
// below.
var (
	upgradeConnectTimeout = 30 * time.Second
	upgradeStallTimeout   = 60 * time.Second
	upgradeOverallTimeout = 30 * time.Minute
)

func upgradeDownload(url, dest string, verbose bool) error {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: upgradeConnectTimeout}).DialContext,
		TLSHandshakeTimeout:   upgradeConnectTimeout,
		ResponseHeaderTimeout: upgradeConnectTimeout,
		Proxy:                 http.ProxyFromEnvironment, // honour HTTP(S)_PROXY on HPC nodes
	}
	// No Client.Timeout — a total deadline would reintroduce the very
	// bug we're fixing. The stall watchdog below bounds inactivity; the
	// overall context bounds the absolute worst case.
	client := &http.Client{Transport: transport}

	ctx, cancel := context.WithTimeout(context.Background(), upgradeOverallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d while downloading %s", resp.StatusCode, url)
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()

	// Stall watchdog: cancel the request if no bytes arrive for
	// upgradeStallTimeout. Reset on every successful read via the
	// stallReader wrapper. A steadily-progressing slow download keeps
	// resetting it and is never interrupted.
	stall := time.AfterFunc(upgradeStallTimeout, cancel)
	defer stall.Stop()
	reader := &stallReader{r: resp.Body, reset: func() { stall.Reset(upgradeStallTimeout) }}

	n, err := io.Copy(out, reader)
	if err != nil {
		// Either the stall watchdog cancelled (ctx.Canceled) or the
		// overall backstop expired (ctx.DeadlineExceeded); both surface
		// here as a context error on the request. Map to one actionable
		// message rather than the opaque "context canceled".
		if ctx.Err() != nil {
			return fmt.Errorf("download stalled (no data for %s) or exceeded %s overall — "+
				"the network/proxy is likely the cause. Try again, set HTTP(S)_PROXY if your "+
				"site needs one, or download the binary manually with curl -C -",
				upgradeStallTimeout, upgradeOverallTimeout)
		}
		return err
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "Downloaded %d bytes to %s\n", n, dest)
	}
	if n < 1024 {
		return fmt.Errorf("downloaded file is suspiciously small (%d bytes)", n)
	}
	return nil
}

// stallReader wraps an io.Reader and calls reset() after every read that
// returns at least one byte. Paired with a time.AfterFunc(cancel), this
// implements an inactivity ("stall") timeout: as long as data keeps
// flowing the timer is pushed forward, but a connection that goes quiet
// for the timeout window gets its context cancelled, unblocking the
// io.Copy with a context error. Progress — not total elapsed time — is
// what keeps a slow download alive.
type stallReader struct {
	r     io.Reader
	reset func()
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.reset()
	}
	return n, err
}

// upgradeReplace swaps the new binary into place.
//
// On Linux/macOS, os.Rename works fine even with the binary running — the
// kernel keeps the old inode mapped for the current process.
//
// On Windows, the running .exe is typically locked: a direct Rename over it
// fails with "file in use" depending on the OS version and any antivirus.
// We do the safe two-step instead:
//
//   1. current → current+".old"   (works on Windows because we're renaming
//                                   the running file within its own dir,
//                                   which the OS permits even when locked)
//   2. newPath → current          (no destination in the way now)
//
// The ".old" file remains on disk until the user re-launches mus and we
// can sweep it (see sweepStaleUpgradeBackup). On Linux/macOS the .old
// file is also a useful rollback option but not strictly required.
func upgradeReplace(current, newPath string) error {
	if runtime.GOOS == "windows" {
		oldBackup := current + ".old"
		_ = os.Remove(oldBackup) // clear any leftover from a previous upgrade
		if err := os.Rename(current, oldBackup); err != nil {
			return fmt.Errorf("move running binary aside: %w", err)
		}
		if err := os.Rename(newPath, current); err != nil {
			// Roll back so the user isn't left without a mus.exe.
			_ = os.Rename(oldBackup, current)
			return fmt.Errorf("install new binary: %w", err)
		}
		return nil
	}
	return os.Rename(newPath, current)
}

// sweepStaleUpgradeBackup removes a leftover `<self>.old` file from a
// previous `mus upgrade` on Windows. Called once at process startup
// (best-effort, silent on failure). On Linux/macOS this is a no-op
// because upgradeReplace doesn't create a .old there.
func sweepStaleUpgradeBackup() {
	if runtime.GOOS != "windows" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	_ = os.Remove(self + ".old")
}

func versionEqual(current, target string) bool {
	// Strip the leading 'v' the Makefile uses for tags. The compiled-in
	// Version is set by ldflags to whatever VERSION holds at build time —
	// could be "0.1.0" or "v0.1.0" depending on how `make release` was run.
	c := strings.TrimPrefix(current, "v")
	t := strings.TrimPrefix(target, "v")
	return c == t
}
