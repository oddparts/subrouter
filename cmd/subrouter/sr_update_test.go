//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type updateFixture struct {
	root           string
	binary         string
	u              *updater
	out            *bytes.Buffer
	mu             sync.Mutex
	latest         string
	corruptSum     bool
	releaseVersion string
}

func fakeBinaryScript(version string) []byte {
	return []byte(fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = version ]; then echo \"${0##*/} %s (commit test, built now, go)\"; fi\nexit 0\n", version))
}

// newUpdateFixture builds an isolated release server and binary install.
func newUpdateFixture(t *testing.T, installed string) *updateFixture {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(binDir, "subrouter")
	if err := os.WriteFile(binary, fakeBinaryScript(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"sr", "cx"} {
		if err := os.Symlink(binary, filepath.Join(binDir, alias)); err != nil {
			t.Fatal(err)
		}
	}
	f := &updateFixture{
		root:   root,
		binary: binary,
		out:    &bytes.Buffer{},
		latest: "v1.1.0",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		latest := f.latest
		f.mu.Unlock()
		http.Redirect(w, r, "/releases/tag/"+latest, http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("release page")) })
	mux.HandleFunc("/download/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/download/"), "/")
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		tag, name := parts[0], parts[1]
		f.mu.Lock()
		reported := f.releaseVersion
		f.mu.Unlock()
		if reported == "" {
			reported = tag
		}
		body := fakeBinaryScript(reported)
		switch name {
		case "SHA256SUMS":
			sum := sha256.Sum256(body)
			digest := hex.EncodeToString(sum[:])
			f.mu.Lock()
			if f.corruptSum {
				digest = strings.Repeat("0", 64)
			}
			f.mu.Unlock()
			fmt.Fprintf(w, "%s  %s\n%s  subrouter_%s_freebsd_386\n", digest, f.u.assetName(tag), strings.Repeat("1", 64), strings.TrimPrefix(tag, "v"))
		case f.u.assetName(tag):
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	f.u = &updater{
		goos:           "linux",
		goarch:         "amd64",
		executable:     func() (string, error) { return binary, nil },
		lookPath:       func(string) (string, error) { return "", os.ErrNotExist },
		environ:        func(string) string { return "" },
		client:         server.Client(),
		latestURL:      server.URL + "/releases/latest",
		apiLatestURL:   server.URL + "/api/latest",
		downloadBase:   func(tag string) string { return server.URL + "/download/" + tag },
		teamPlistGlob:  filepath.Join(root, "LaunchDaemons", "ai.manaflow.subrouter*.plist"),
		linuxTeamUnits: []string{filepath.Join(root, "etc", "subrouter-autoupdate.timer")},
		runBinary:      runBinaryOutput,
		now:            time.Now,
		out:            f.out,
		in:             strings.NewReader(""),
		programName:    "sr",
	}
	return f
}

func (f *updateFixture) installedVersion() string {
	return f.u.binaryVersion(context.Background(), f.binary)
}

func TestUpdateCheckOnlyReports(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--check"}); err != nil {
		t.Fatalf("update --check: %v\n%s", err, f.out)
	}
	out := f.out.String()
	for _, want := range []string{"installed  v1.0.0", "available  v1.1.0", "update available"} {
		if !strings.Contains(out, want) {
			t.Fatalf("--check output missing %q:\n%s", want, out)
		}
	}
	if got := f.installedVersion(); got != "v1.0.0" {
		t.Fatalf("--check changed the install: version=%s", got)
	}
}

func TestUpdateInstallsVerifiesAndKeepsBackup(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != "v1.1.0" {
		t.Fatalf("installed version = %q, want v1.1.0", got)
	}
	backup := filepath.Join(filepath.Dir(f.binary), updateBackupDirName, "subrouter-v1.0.0")
	if got := f.u.binaryVersion(context.Background(), backup); got != "v1.0.0" {
		t.Fatalf("backup %s reports %q", backup, got)
	}
	if got := f.u.binaryVersion(context.Background(), filepath.Join(filepath.Dir(f.binary), "sr")); got != "v1.1.0" {
		t.Fatalf("sr alias reports %q after update", got)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(f.binary), ".subrouter.*"))
	if len(leftovers) != 0 {
		t.Fatalf("staging files left behind: %v", leftovers)
	}
}

func TestUpdateInstallsRequestedVersion(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--version", "0.9.0", "--yes"}); err != nil {
		t.Fatalf("update --version: %v\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != "v0.9.0" {
		t.Fatalf("installed version = %q, want v0.9.0", got)
	}
}

func TestUpdateRejectsAssetReportingDifferentVersion(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	f.mu.Lock()
	f.releaseVersion = "v1.5.0"
	f.mu.Unlock()
	err := f.u.runUpdateArgs(context.Background(), []string{"--yes"})
	if err == nil || !strings.Contains(err.Error(), "reports version v1.5.0") {
		t.Fatalf("update accepted a differently versioned release: %v", err)
	}
	if got := f.installedVersion(); got != "v1.0.0" {
		t.Fatalf("installed version = %q, want v1.0.0", got)
	}
}

func TestUpdateRejectsChecksumMismatch(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	f.mu.Lock()
	f.corruptSum = true
	f.mu.Unlock()
	err := f.u.runUpdateArgs(context.Background(), []string{"--yes"})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("update with a bad checksum: err=%v", err)
	}
	if got := f.installedVersion(); got != "v1.0.0" {
		t.Fatalf("bad checksum changed the install: version=%s", got)
	}
}

func TestUpdateRequiresYesWithoutTerminal(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	err := f.u.runUpdateArgs(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("non-interactive update without --yes: err=%v", err)
	}
	if got := f.installedVersion(); got != "v1.0.0" {
		t.Fatalf("unconfirmed update changed the binary to %s", got)
	}
}

func TestUpdateAlreadyCurrentDoesNothing(t *testing.T) {
	f := newUpdateFixture(t, "v1.1.0")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.out.String(), "already at v1.1.0") {
		t.Fatalf("current version was not reported:\n%s", f.out)
	}
}

func TestUpdateUsesInvokedBinaryWithLegacyServiceInstalled(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	daemon := filepath.Join(f.root, "legacy-subrouter")
	if err := os.WriteFile(daemon, fakeBinaryScript("v1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(f.root, "home", ".config", "systemd", "user", "subrouter.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	unitBody := fmt.Sprintf("[Service]\nExecStart=%q serve\n", daemon)
	if err := os.WriteFile(unit, []byte(unitBody), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != "v1.1.0" {
		t.Errorf("invoked binary reports %q, want v1.1.0", got)
	}
	if got := f.u.binaryVersion(context.Background(), daemon); got != "v1.0.0" {
		t.Errorf("service binary reports %q, want v1.0.0", got)
	}
}

func TestUpdateDefersWhileAnotherUpdateHoldsTheLease(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	dir := backupDir(f.binary)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	release, err := tryLockUpdateLease(filepath.Join(dir, ".update.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	err = f.u.runUpdateArgs(context.Background(), []string{"--yes"})
	if err == nil || !strings.Contains(err.Error(), "another update or deployment") {
		t.Fatalf("concurrent update: err=%v", err)
	}
	if got := f.installedVersion(); got != "v1.0.0" {
		t.Fatalf("concurrent update changed the binary to %s", got)
	}
}

func TestUpdateRefusesTeamLaunchDaemon(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	f.u.goos = "darwin"
	dir := filepath.Dir(f.u.teamPlistGlob)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `<plist version="1.0"><dict><key>ProgramArguments</key><array>
<string>/usr/local/libexec/subrouter-supervisor</string><string>supervise</string>
<string>--worker-bin</string><string>` + f.binary + `</string></array></dict></plist>`
	if err := os.WriteFile(filepath.Join(dir, "ai.manaflow.subrouter-team.plist"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--yes"}, {"--check"}} {
		err := f.u.runUpdateArgs(context.Background(), args)
		if err == nil || !strings.Contains(err.Error(), "Ansible-managed container") {
			t.Fatalf("update %v on a team host: err=%v", args, err)
		}
	}
	if err := f.u.runRollbackArgs(context.Background(), []string{"--yes"}); err == nil || !strings.Contains(err.Error(), "team LaunchDaemon") {
		t.Fatalf("rollback on a team host: err=%v", err)
	}
	if got := f.installedVersion(); got != "v1.0.0" {
		t.Fatalf("team binary was changed to %s", got)
	}
}

func TestUpdateRefusesLinuxTeamHost(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	unit := f.u.linuxTeamUnits[0]
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := f.u.runUpdateArgs(context.Background(), []string{"--yes"})
	if err == nil || !strings.Contains(err.Error(), "team deployment") {
		t.Fatalf("update on a GCP team host: err=%v", err)
	}
}

func TestUpdateRefusesPackageManagerWrappers(t *testing.T) {
	for _, tc := range []struct {
		shim string
		want string
	}{
		{"#!/usr/bin/env node\nrequire(\"./runner\").run(\"sr\");\n", "managed by the npm package"},
		{"#!/usr/bin/python3\nfrom subrouter_cli import sr\n", "managed by the Python package"},
	} {
		f := newUpdateFixture(t, "v1.0.0")
		shim := filepath.Join(f.root, "shim-sr")
		if err := os.WriteFile(shim, []byte(tc.shim), 0o755); err != nil {
			t.Fatal(err)
		}
		f.u.lookPath = func(string) (string, error) { return shim, nil }
		for _, cache := range []string{"cache", filepath.Join("cache", strings.Repeat("a", 64))} {
			cached := filepath.Join(f.root, cache, "1.0.0", "subrouter_1.0.0_linux_amd64")
			if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cached, fakeBinaryScript("v1.0.0"), 0o755); err != nil {
				t.Fatal(err)
			}
			f.u.executable = func() (string, error) { return cached, nil }
			err := f.u.runUpdateArgs(context.Background(), []string{"--yes"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "install from a release or with go install") {
				t.Fatalf("wrapper install at %s: err=%v, want %q", cache, err, tc.want)
			}
			if got := f.u.binaryVersion(context.Background(), cached); got != "v1.0.0" {
				t.Fatalf("wrapper cache at %s was modified: %s", cache, got)
			}
		}
	}
}

func TestRollbackRestoresNewestBackupAndRollsForward(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out)
	}
	if err := f.u.runRollbackArgs(context.Background(), []string{"--yes"}); err != nil {
		t.Fatalf("rollback: %v\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != "v1.0.0" {
		t.Fatalf("after rollback installed=%s", got)
	}
	// The binary rolled back from is kept, so rollback --to can go forward.
	if err := f.u.runRollbackArgs(context.Background(), []string{"--to", "v1.1.0", "--yes"}); err != nil {
		t.Fatalf("rollback --to v1.1.0: %v\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != "v1.1.0" {
		t.Fatalf("after rollback --to installed=%s", got)
	}
	f.out.Reset()
	if err := f.u.runRollbackArgs(context.Background(), []string{"--list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.out.String(), "v1.0.0") || !strings.Contains(f.out.String(), "v1.1.0") {
		t.Fatalf("--list output:\n%s", f.out)
	}
}

func TestRollbackRejectsAnUnrunnableBackup(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(backupDir(f.binary), "subrouter-v1.0.0")
	if err := os.WriteFile(backup, []byte("invalid executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.u.runRollbackArgs(context.Background(), []string{"--yes"}); err == nil || !strings.Contains(err.Error(), "does not run") {
		t.Fatalf("rollback with a corrupt backup: %v", err)
	}
	if got := f.installedVersion(); got != "v1.1.0" {
		t.Fatalf("installed version after failed rollback = %q, want v1.1.0", got)
	}
}

func TestRollbackWithoutBackupsExplains(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	err := f.u.runRollbackArgs(context.Background(), []string{"--yes"})
	if err == nil || !strings.Contains(err.Error(), "no backup") {
		t.Fatalf("rollback with nothing kept: err=%v", err)
	}
}

func TestUpdateKeepsOnlyThreeBackups(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.0")
	for i, tag := range []string{"v1.1.0", "v1.2.0", "v1.3.0", "v1.4.0"} {
		f.mu.Lock()
		f.latest = tag
		f.mu.Unlock()
		// Distinct modification times order the backups.
		f.u.now = func() time.Time { return time.Now().Add(time.Duration(i) * time.Minute) }
		if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err != nil {
			t.Fatalf("update to %s: %v\n%s", tag, err, f.out)
		}
	}
	backups := f.u.listBackups(f.binary)
	if len(backups) != updateKeepBackups {
		t.Fatalf("kept %d backups, want %d: %+v", len(backups), updateKeepBackups, backups)
	}
	if backups[0].version != "v1.3.0" || backups[2].version != "v1.1.0" {
		t.Fatalf("kept the wrong backups: %+v", backups)
	}
}

func TestResolveTagFallsBackToReleaseAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/latest" {
			_, _ = w.Write([]byte(`{"tag_name":"v2.3.4"}`))
			return
		}
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer server.Close()
	u := &updater{client: server.Client(), latestURL: server.URL + "/releases/latest", apiLatestURL: server.URL + "/api/latest"}
	tag, err := u.resolveTag(context.Background(), "")
	if err != nil || tag != "v2.3.4" {
		t.Fatalf("resolveTag = %q, %v", tag, err)
	}
	if _, err := u.resolveTag(context.Background(), "latest; rm -rf /"); err == nil {
		t.Fatal("resolveTag accepted a malformed version")
	}
}

func TestPlistProgramArgumentsIgnoresNestedArrays(t *testing.T) {
	body := `<plist><dict>
<key>EnvironmentVariables</key><dict><key>ProgramArguments</key><string>nope</string></dict>
<key>ProgramArguments</key><array><string>/bin/subrouter</string><string>serve</string></array>
</dict></plist>`
	got, err := plistProgramArguments([]byte(body))
	if err != nil || len(got) != 2 || got[0] != "/bin/subrouter" || got[1] != "serve" {
		t.Fatalf("plistProgramArguments = %q, %v", got, err)
	}
}

// TestCompareReleaseVersions verifies semver and pseudo-version ordering.
func TestCompareReleaseVersions(t *testing.T) {
	const pseudo = "v0.1.134-0.20260927095747-b5bd50354af3"
	for _, tc := range []struct {
		left, right string
		want        int
		ok          bool
	}{
		{"v0.1.133", "v0.1.133", 0, true},
		{"0.1.133", "v0.1.133", 0, true},
		{"v0.1.134", "v0.1.133", 1, true},
		{"v0.1.9", "v0.1.10", -1, true},
		{"v1.0.0", "v0.99.99", 1, true},
		{"v2026.11.28", "v2026.11.29", -1, true},
		{"v2026.11.28-rc.1", "v2026.11.28", -1, true},
		{"v2026.11.28-rc.9", "v2026.11.28-rc.10", -1, true},
		{pseudo, "v0.1.133", 1, true},
		{pseudo, "v0.1.134", -1, true},
		{pseudo + "+dirty", "v0.1.133", 1, true},
		{"v0.1.134-0.20260927095747-b5bd50354af3", "v0.1.134-0.20260928000000-000000000000", -1, true},
		{"v1.0.0-alpha", "v1.0.0-alpha.1", -1, true},
		{"v1.0.0-alpha.1", "v1.0.0-alpha.beta", -1, true},
		{"v1.0.0-beta.2", "v1.0.0-beta.11", -1, true},
		{"v1.0.0-rc.1", "v1.0.0", -1, true},
		{"devel", "v0.1.133", 0, false},
		{"", "v0.1.133", 0, false},
		{"v0.1", "v0.1.133", 0, false},
		{"v0.1.133", "local:abcdef", 0, false},
	} {
		got, ok := compareReleaseVersions(tc.left, tc.right)
		if got != tc.want || ok != tc.ok {
			t.Errorf("compareReleaseVersions(%q, %q) = %d, %v; want %d, %v", tc.left, tc.right, got, ok, tc.want, tc.ok)
		}
		if tc.ok {
			if back, _ := compareReleaseVersions(tc.right, tc.left); back != -tc.want {
				t.Errorf("compareReleaseVersions(%q, %q) = %d, not the inverse", tc.right, tc.left, back)
			}
		}
	}
}

// TestSameVersionIgnoresBuildMetadata verifies semver build metadata is non-ordering.
func TestSameVersionIgnoresBuildMetadata(t *testing.T) {
	if !sameVersion("v0.1.146+main.f8124b9f", "v0.1.146") {
		t.Fatal("sameVersion treated a main build of the same release as newer")
	}
}

// A build from main reports a Go pseudo-version that is newer than the latest
// release; `update` without --version must not offer or perform a downgrade.
func TestUpdateRefusesToDowngradeAPseudoVersionBuild(t *testing.T) {
	const pseudo = "v1.1.1-0.20260927095747-b5bd50354af3"
	f := newUpdateFixture(t, pseudo)
	if err := f.u.runUpdateArgs(context.Background(), []string{"--check"}); err != nil {
		t.Fatalf("update --check: %v\n%s", err, f.out)
	}
	out := f.out.String()
	if strings.Contains(out, "update available") || !strings.Contains(out, "newer than the latest release v1.1.0") {
		t.Fatalf("--check offered a downgrade:\n%s", out)
	}

	f.out.Reset()
	err := f.u.runUpdateArgs(context.Background(), []string{"--yes"})
	if err == nil || !strings.Contains(err.Error(), "newer than the latest release v1.1.0") || !strings.Contains(err.Error(), "--version v1.1.0") {
		t.Fatalf("update err = %v, want a refusal naming --version\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != pseudo {
		t.Fatalf("refused update changed the install: version=%s", got)
	}

	// Asking for the release by name is an intentional downgrade.
	if err := f.u.runUpdateArgs(context.Background(), []string{"--version", "v1.1.0", "--yes"}); err != nil {
		t.Fatalf("update --version: %v\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != "v1.1.0" {
		t.Fatalf("installed version = %q, want v1.1.0", got)
	}
}

// A pseudo-version built before the latest release is older and updates.
func TestUpdateUpgradesAnOlderPseudoVersionBuild(t *testing.T) {
	f := newUpdateFixture(t, "v1.0.1-0.20260101000000-abcdefabcdef")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--check"}); err != nil {
		t.Fatalf("update --check: %v\n%s", err, f.out)
	}
	if !strings.Contains(f.out.String(), "update available") {
		t.Fatalf("--check did not offer the newer release:\n%s", f.out)
	}
	if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out)
	}
	if got := f.installedVersion(); got != "v1.1.0" {
		t.Fatalf("installed version = %q, want v1.1.0", got)
	}
}

// A plain `go build` reports "devel", which cannot be ordered against a
// release, so update names the latest release and leaves the build alone.
func TestUpdateLeavesADevelopmentBuild(t *testing.T) {
	f := newUpdateFixture(t, "devel")
	if err := f.u.runUpdateArgs(context.Background(), []string{"--check"}); err != nil {
		t.Fatalf("update --check: %v\n%s", err, f.out)
	}
	out := f.out.String()
	if strings.Contains(out, "update available") || !strings.Contains(out, "development build; latest release is v1.1.0") {
		t.Fatalf("--check output for a devel build:\n%s", out)
	}
	if err := f.u.runUpdateArgs(context.Background(), []string{"--yes"}); err == nil || !strings.Contains(err.Error(), "development build") {
		t.Fatalf("update err = %v, want a development build refusal", err)
	}
	if got := f.installedVersion(); got != "devel" {
		t.Fatalf("refused update changed the install: version=%s", got)
	}
}
