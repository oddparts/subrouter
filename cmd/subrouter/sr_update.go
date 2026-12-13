package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// Updates verify releases and retain the outgoing binary for rollback.

const (
	updateBackupDirName  = ".subrouter-backups"
	updateKeepBackups    = 3
	updateMaxAssetBytes  = 512 << 20
	updateRunTimeout     = 15 * time.Second
	teamLaunchDaemonGlob = "/Library/LaunchDaemons/ai.manaflow.subrouter*.plist"
)

var releaseTagPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$`)

const srUpdateHelp = `Usage:
  sr update [--version vX.Y.Z] [--check] [--yes]
  sr rollback [--to vX.Y.Z] [--list] [--yes]

update    Replace this CLI binary with the latest release or --version.
          --check compares the installed and available versions.
          Without --version, newer builds and development builds stay in place.
rollback  Restore the newest kept backup or the version named by --to.
          The last three replaced binaries are kept in .subrouter-backups/
          next to the installed binary. --list prints them.

Manage running servers through your deployment. Upgrade package-managed
installs through their package manager.
`

type updater struct {
	goos, goarch string

	executable func() (string, error)
	lookPath   func(string) (string, error)
	environ    func(string) string

	client            *http.Client
	latestURL         string
	apiLatestURL      string
	downloadBase      func(tag string) string
	releaseTokenFile  string
	releaseAuthOrigin string

	teamPlistGlob  string
	linuxTeamUnits []string

	runBinary     func(ctx context.Context, path string, args ...string) (string, error)
	now           func() time.Time
	isInteractive bool
	in            io.Reader
	out           io.Writer
	programName   string
}

func newDefaultUpdater(in io.Reader, out io.Writer) *updater {
	home, _ := os.UserHomeDir()
	repository := releaseRepository()
	base := repository + "/releases"
	readFile, readOrigin := releaseReadCredential(home, repository)
	return &updater{
		goos:              runtime.GOOS,
		goarch:            releaseArch(runtime.GOARCH),
		executable:        os.Executable,
		lookPath:          exec.LookPath,
		environ:           os.Getenv,
		client:            &http.Client{Timeout: 10 * time.Minute},
		releaseTokenFile:  readFile,
		releaseAuthOrigin: readOrigin,
		latestURL:         envOrDefault("SUBROUTER_RELEASE_LATEST_URL", base+"/latest"),
		apiLatestURL:      envOrDefault("SUBROUTER_RELEASE_API_URL", releaseAPIURL(repository)),
		downloadBase: func(tag string) string {
			if override := strings.TrimSpace(os.Getenv("SUBROUTER_DOWNLOAD_BASE")); override != "" {
				return strings.TrimRight(override, "/")
			}
			return base + "/download/" + tag
		},
		teamPlistGlob:  teamLaunchDaemonGlob,
		linuxTeamUnits: []string{"/etc/systemd/system/subrouter-autoupdate.timer", "/etc/systemd/system/subrouter-front.service", "/etc/systemd/system/subrouter-slot@.service"},
		runBinary:      runBinaryOutput,
		now:            time.Now,
		isInteractive:  readerIsTerminal(in),
		in:             in,
		out:            out,
		programName:    programBase(),
	}
}

// releaseArch maps GOARCH to the architecture suffix in release assets.
func releaseArch(goarch string) string {
	if goarch != "arm" {
		return goarch
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "GOARM" && strings.HasPrefix(setting.Value, "6") {
				return "armv6"
			}
		}
	}
	return "armv7"
}

func runUpdateCommand(program string, args []string) error {
	u := newDefaultUpdater(os.Stdin, os.Stdout)
	u.programName = program
	return u.runUpdateArgs(context.Background(), args)
}

func runRollbackCommand(program string, args []string) error {
	u := newDefaultUpdater(os.Stdin, os.Stdout)
	u.programName = program
	return u.runRollbackArgs(context.Background(), args)
}

type updateOptions struct {
	version string
	check   bool
	yes     bool
}

type rollbackOptions struct {
	to   string
	list bool
	yes  bool
}

func (u *updater) runUpdateArgs(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var opts updateOptions
	flags.StringVar(&opts.version, "version", "", "release tag to install instead of the latest")
	flags.BoolVar(&opts.check, "check", false, "only report installed and available versions")
	flags.BoolVar(&opts.yes, "yes", false, "do not ask for confirmation")
	flags.BoolVar(&opts.yes, "y", false, "do not ask for confirmation")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(u.out, srUpdateHelp)
			return nil
		}
		return fmt.Errorf("%w\n%s", err, srUpdateHelp)
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q\n%s", flags.Arg(0), srUpdateHelp)
	}
	return u.update(ctx, opts)
}

func (u *updater) runRollbackArgs(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("rollback", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var opts rollbackOptions
	flags.StringVar(&opts.to, "to", "", "kept version to restore instead of the newest backup")
	flags.BoolVar(&opts.list, "list", false, "list kept backups")
	flags.BoolVar(&opts.yes, "yes", false, "do not ask for confirmation")
	flags.BoolVar(&opts.yes, "y", false, "do not ask for confirmation")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(u.out, srUpdateHelp)
			return nil
		}
		return fmt.Errorf("%w\n%s", err, srUpdateHelp)
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q\n%s", flags.Arg(0), srUpdateHelp)
	}
	return u.rollback(ctx, opts)
}

// ---------------------------------------------------------------------------
// Detection

func (u *updater) binaryPath() (string, error) {
	exe, err := u.executable()
	if err != nil {
		return "", fmt.Errorf("locate the running binary: %w", err)
	}
	exe = resolvePath(exe)
	if manager, ok := u.wrapperManager(exe); ok {
		return "", wrapperRefusal(manager, exe)
	}
	if err := u.refuseTeamManaged(exe); err != nil {
		return "", err
	}
	return exe, nil
}

// refuseTeamManaged refuses binaries that a team deployment replaces through
// its own staged, guarded path.
func (u *updater) refuseTeamManaged(exe string) error {
	switch u.goos {
	case "darwin":
		plists, _ := filepath.Glob(u.teamPlistGlob)
		for _, plist := range plists {
			body, err := os.ReadFile(plist)
			if err != nil {
				continue
			}
			arguments, err := plistProgramArguments(body)
			if err != nil {
				continue
			}
			for _, path := range []string{firstOrEmpty(arguments), argumentValue(arguments, "--worker-bin")} {
				if path != "" && resolvePath(path) == exe {
					return fmt.Errorf("%s is managed by the team LaunchDaemon %s. Migrate the server to an Ansible-managed container.", exe, filepath.Base(plist))
				}
			}
		}
	case "linux":
		for _, unit := range u.linuxTeamUnits {
			if _, err := os.Stat(unit); err == nil {
				return fmt.Errorf("this host is a team deployment (%s exists). Migrate it to an Ansible-managed container before using %s update", unit, u.programName)
			}
		}
	}
	return nil
}

// wrapperManager recognizes a package cache binary by the version shared by
// its parent directory and filename, regardless of the cache root.
func (u *updater) wrapperManager(exe string) (string, bool) {
	base := strings.TrimSuffix(filepath.Base(exe), ".exe")
	version := filepath.Base(filepath.Dir(exe))
	if !strings.HasPrefix(base, "subrouter_"+version+"_") {
		return "", false
	}
	if u.environ("npm_config_user_agent") != "" || u.environ("npm_execpath") != "" {
		return "npm", true
	}
	for _, name := range []string{"sr", "subrouter"} {
		shim, err := u.lookPath(name)
		if err != nil {
			continue
		}
		head := make([]byte, 256)
		file, err := os.Open(shim)
		if err != nil {
			continue
		}
		n, _ := file.Read(head)
		file.Close()
		text := string(head[:n])
		switch {
		case strings.Contains(text, "node"):
			return "npm", true
		case strings.Contains(text, "python") || strings.Contains(text, "subrouter_cli"):
			return "pip", true
		}
	}
	return "package manager", true
}

func wrapperRefusal(manager, exe string) error {
	switch manager {
	case "npm":
		return fmt.Errorf("%s is downloaded by the npm package; upgrade with\n  npm install -g subrouter@latest\n(or subrouter@X.Y.Z for a specific release)", exe)
	case "pip":
		return fmt.Errorf("%s is downloaded by the Python package; upgrade with\n  pip install --upgrade subrouter\n(or 'pipx upgrade subrouter', or subrouter==X.Y.Z for a specific release)", exe)
	}
	return fmt.Errorf("%s is downloaded by the npm or pip package; upgrade it with 'npm install -g subrouter@latest' or 'pip install --upgrade subrouter'", exe)
}

func resolvePath(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func firstOrEmpty(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func argumentValue(arguments []string, name string) string {
	for i, argument := range arguments {
		if argument == name && i+1 < len(arguments) {
			return arguments[i+1]
		}
		if strings.HasPrefix(argument, name+"=") {
			return strings.TrimPrefix(argument, name+"=")
		}
	}
	return ""
}

// plistProgramArguments reads the root dictionary's ProgramArguments array,
// falling back to Program when the array is absent.
func plistProgramArguments(body []byte) ([]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	depth := 0
	pendingKey := ""
	arrayKey := ""
	element := ""
	var arguments []string
	program := ""
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch value := token.(type) {
		case xml.StartElement:
			element = value.Name.Local
			switch element {
			case "dict":
				depth++
			case "array":
				if depth == 1 {
					arrayKey = pendingKey
				}
				depth++
			}
		case xml.EndElement:
			switch value.Name.Local {
			case "dict", "array":
				depth--
				if depth == 1 {
					arrayKey = ""
					pendingKey = ""
				}
			}
			element = ""
		case xml.CharData:
			text := string(value)
			switch {
			case depth == 1 && element == "key":
				pendingKey = strings.TrimSpace(text)
			case depth == 1 && element == "string":
				if pendingKey == "Program" {
					program = strings.TrimSpace(text)
				}
				pendingKey = ""
			case depth == 2 && arrayKey == "ProgramArguments" && element == "string":
				arguments = append(arguments, text)
			}
		}
	}
	if len(arguments) == 0 && program != "" {
		arguments = []string{program}
	}
	return arguments, nil
}

func normalizeVersion(version string) string {
	return strings.TrimPrefix(strings.TrimSpace(version), "v")
}

// sameVersion compares release identities while ignoring semver build metadata.
func sameVersion(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	if cmp, ok := compareReleaseVersions(left, right); ok {
		return cmp == 0
	}
	return normalizeVersion(left) == normalizeVersion(right)
}

// compareReleaseVersions orders two versions with semver precedence, the
// rules Go module versions follow: a prerelease sorts before its release, so
// the pseudo-version v0.1.134-0.20260927095747-b5bd50354af3 of a build made
// after v0.1.133 is newer than v0.1.133 and older than v0.1.134. Build
// metadata (+dirty) is ignored. ok is false when either side is not a semver
// version, such as a "devel" build or a binary too old to report one.
func compareReleaseVersions(left, right string) (cmp int, ok bool) {
	a, okA := parseReleaseVersion(left)
	b, okB := parseReleaseVersion(right)
	if !okA || !okB {
		return 0, false
	}
	for i := range a.core {
		if a.core[i] != b.core[i] {
			return compareNumeric(a.core[i], b.core[i]), true
		}
	}
	switch {
	case len(a.pre) == 0 && len(b.pre) == 0:
		return 0, true
	case len(a.pre) == 0:
		return 1, true
	case len(b.pre) == 0:
		return -1, true
	}
	for i := 0; i < len(a.pre) && i < len(b.pre); i++ {
		if c := comparePrereleaseIdentifier(a.pre[i], b.pre[i]); c != 0 {
			return c, true
		}
	}
	switch {
	case len(a.pre) < len(b.pre):
		return -1, true
	case len(a.pre) > len(b.pre):
		return 1, true
	}
	return 0, true
}

type releaseVersion struct {
	core [3]string
	pre  []string
}

func parseReleaseVersion(version string) (releaseVersion, bool) {
	var parsed releaseVersion
	version = normalizeVersion(version)
	if index := strings.IndexByte(version, '+'); index >= 0 {
		version = version[:index]
	}
	if index := strings.IndexByte(version, '-'); index >= 0 {
		parsed.pre = strings.Split(version[index+1:], ".")
		version = version[:index]
		for _, identifier := range parsed.pre {
			if identifier == "" || !isAlphanumericIdentifier(identifier) {
				return releaseVersion{}, false
			}
		}
	}
	core := strings.Split(version, ".")
	if len(core) != 3 {
		return releaseVersion{}, false
	}
	for i, part := range core {
		if !isNumericIdentifier(part) {
			return releaseVersion{}, false
		}
		parsed.core[i] = part
	}
	return parsed, true
}

func isNumericIdentifier(value string) bool {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func isAlphanumericIdentifier(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
			return false
		}
	}
	return true
}

// compareNumeric compares decimal strings without leading zeros by length
// first, so arbitrarily large components never overflow.
func compareNumeric(left, right string) int {
	switch {
	case len(left) != len(right):
		if len(left) < len(right) {
			return -1
		}
		return 1
	case left < right:
		return -1
	case left > right:
		return 1
	}
	return 0
}

func comparePrereleaseIdentifier(left, right string) int {
	leftNumeric, rightNumeric := isNumericIdentifier(left), isNumericIdentifier(right)
	switch {
	case leftNumeric && rightNumeric:
		return compareNumeric(left, right)
	case leftNumeric:
		return -1
	case rightNumeric:
		return 1
	}
	return strings.Compare(left, right)
}

func displayVersion(version string) string {
	switch {
	case version == "":
		return "unknown"
	case len(version) > 0 && version[0] >= '0' && version[0] <= '9':
		return "v" + version
	}
	return version
}

// binaryVersion asks a binary for its version. Builds before `version` existed
// answer with an error and report "".
func (u *updater) binaryVersion(ctx context.Context, path string) string {
	output, err := u.runBinary(ctx, path, "version")
	if err != nil {
		return ""
	}
	output = strings.TrimSpace(output)
	version, matchesFilename := strings.CutPrefix(output, filepath.Base(path)+" ")
	if !matchesFilename {
		program, rest, _ := strings.Cut(output, " ")
		switch program {
		case "subrouter", "sr", "cx", "subrouter.exe", "sr.exe", "cx.exe":
			version = rest
		default:
			return ""
		}
	}
	fields := strings.Fields(version)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func runBinaryOutput(ctx context.Context, path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, updateRunTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, path, args...)
	output, err := command.Output()
	return string(output), err
}

// ---------------------------------------------------------------------------
// Release resolution and download

func (u *updater) resolveTag(ctx context.Context, requested string) (string, error) {
	if requested = strings.TrimSpace(requested); requested != "" {
		tag := "v" + normalizeVersion(requested)
		if !releaseTagPattern.MatchString(tag) {
			return "", fmt.Errorf("invalid release version %q; expected vX.Y.Z", requested)
		}
		return tag, nil
	}
	// Try the releases/latest
	// redirect is not rate limited; the API is the fallback.
	if request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.latestURL, nil); err == nil {
		if response, err := u.releaseDo(request); err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
			response.Body.Close()
			final := response.Request.URL.Path
			if index := strings.LastIndex(final, "/releases/tag/"); index >= 0 && response.StatusCode < 400 {
				tag := "v" + normalizeVersion(final[index+len("/releases/tag/"):])
				if releaseTagPattern.MatchString(tag) {
					return tag, nil
				}
			}
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.apiLatestURL, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/json")
	response, err := u.releaseDo(request)
	if err != nil {
		return "", fmt.Errorf("resolve latest release: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("resolve latest release: %s answered %s", u.apiLatestURL, response.Status)
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&release); err != nil {
		return "", fmt.Errorf("resolve latest release: %w", err)
	}
	tag := "v" + normalizeVersion(release.TagName)
	if !releaseTagPattern.MatchString(tag) {
		return "", fmt.Errorf("resolve latest release: unexpected tag %q", release.TagName)
	}
	return tag, nil
}

func (u *updater) assetName(tag string) string {
	suffix := ""
	if u.goos == "windows" {
		suffix = ".exe"
	}
	return fmt.Sprintf("subrouter_%s_%s_%s%s", normalizeVersion(tag), u.goos, u.goarch, suffix)
}

// download fetches the release asset into dir (so the final rename is atomic)
// and verifies it against the release's SHA256SUMS:
// one and only one matching line, and a matching digest.
func (u *updater) download(ctx context.Context, tag, dir string) (string, error) {
	asset := u.assetName(tag)
	base := u.downloadBase(tag)
	sums, err := u.fetch(ctx, base+"/SHA256SUMS", 1<<20)
	if err != nil {
		return "", err
	}
	var expected []string
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && (fields[1] == asset || fields[1] == "*"+asset) {
			expected = append(expected, strings.ToLower(fields[0]))
		}
	}
	if len(expected) != 1 {
		return "", fmt.Errorf("expected exactly one checksum for %s in SHA256SUMS, found %d", asset, len(expected))
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+asset, nil)
	if err != nil {
		return "", err
	}
	response, err := u.releaseDo(request)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", asset, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %s", asset, response.Status)
	}
	file, err := os.CreateTemp(dir, ".subrouter.update.*")
	if err != nil {
		return "", writableError(dir, err, u.programName)
	}
	staged := file.Name()
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, updateMaxAssetBytes))
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		os.Remove(staged)
		return "", fmt.Errorf("download %s: %w", asset, err)
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != expected[0] {
		os.Remove(staged)
		return "", fmt.Errorf("checksum mismatch for %s", asset)
	}
	if err := os.Chmod(staged, 0o755); err != nil {
		os.Remove(staged)
		return "", err
	}
	return staged, nil
}

func (u *updater) fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := u.releaseDo(request)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, limit))
}

func writableError(dir string, err error, program string) error {
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("cannot write to %s; re-run as 'sudo %s' for a system-wide install: %w", dir, program, err)
	}
	return err
}

// ---------------------------------------------------------------------------
// Backups

type binaryBackup struct {
	path    string
	version string
	modTime time.Time
}

func backupDir(binary string) string {
	return filepath.Join(filepath.Dir(binary), updateBackupDirName)
}

func (u *updater) backupExt() string {
	if u.goos == "windows" {
		return ".exe"
	}
	return ""
}

var unsafeBackupChars = regexp.MustCompile(`[^0-9A-Za-z.+_-]`)

// backup keeps a copy of binary named for the version it reports, so rollback
// can offer versions rather than timestamps.
func (u *updater) backup(binary, version string) (string, error) {
	dir := backupDir(binary)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", writableError(dir, err, u.programName)
	}
	label := displayVersion(version)
	if version == "" {
		sum, err := fileSHA256(binary)
		if err != nil {
			return "", err
		}
		label = "unknown-" + sum[:12]
	}
	label = unsafeBackupChars.ReplaceAllString(label, "_")
	destination := filepath.Join(dir, "subrouter-"+label+u.backupExt())
	if err := copyFileAtomic(binary, destination); err != nil {
		return "", fmt.Errorf("back up %s: %w", binary, err)
	}
	now := u.now()
	_ = os.Chtimes(destination, now, now)
	return destination, nil
}

func (u *updater) listBackups(binary string) []binaryBackup {
	dir := backupDir(binary)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var backups []binaryBackup
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "subrouter-") || strings.HasPrefix(name, ".") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		label := strings.TrimSuffix(strings.TrimPrefix(name, "subrouter-"), ".exe")
		version := label
		if strings.HasPrefix(label, "unknown-") {
			version = ""
		}
		backups = append(backups, binaryBackup{path: filepath.Join(dir, name), version: version, modTime: info.ModTime()})
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].modTime.After(backups[j].modTime) })
	return backups
}

func (u *updater) pruneBackups(binary string) {
	backups := u.listBackups(binary)
	for i := updateKeepBackups; i < len(backups); i++ {
		_ = os.Remove(backups[i].path)
	}
}

func backupLabel(b binaryBackup) string {
	if b.version == "" {
		return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(b.path), "subrouter-"), ".exe")
	}
	return b.version
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func copyFileAtomic(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.CreateTemp(filepath.Dir(destination), ".subrouter.copy.*")
	if err != nil {
		return err
	}
	tmp := output.Name()
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if err := errors.Join(copyErr, closeErr, os.Chmod(tmp, 0o755)); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, destination); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Replace the binary

// swap moves staged over the installed binary. POSIX rename is atomic even
// while the old binary runs; Windows cannot replace a running executable but
// can rename it aside first.
func (u *updater) swap(staged, binary string) error {
	previousSHA, _ := fileSHA256(binary)
	if u.goos == "windows" {
		aside := binary + ".old"
		_ = os.Remove(aside)
		if err := os.Rename(binary, aside); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(staged, binary); err != nil {
			_ = os.Rename(aside, binary)
			return err
		}
		_ = os.Remove(aside)
	} else if err := os.Rename(staged, binary); err != nil {
		return writableError(filepath.Dir(binary), err, u.programName)
	}
	u.refreshAliases(binary, previousSHA)
	return nil
}

// refreshAliases keeps sr and cx next to the binary pointing at the new build.
// Symlinks already follow the rename; a plain copy of the old binary (Windows,
// or an install without symlinks) is replaced too.
func (u *updater) refreshAliases(binary, previousSHA string) {
	for _, alias := range []string{"sr", "cx"} {
		path := filepath.Join(filepath.Dir(binary), alias+u.backupExt())
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		sum, err := fileSHA256(path)
		if err != nil || previousSHA == "" || sum != previousSHA {
			continue
		}
		if err := copyFileAtomic(binary, path); err != nil {
			fmt.Fprintf(u.out, "warning: could not refresh %s: %v\n", path, err)
		}
	}
}

// lockBinary serializes updates of the same executable.
func (u *updater) lockBinary(binary string) (func(), error) {
	dir := backupDir(binary)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, writableError(dir, err, u.programName)
	}
	path := filepath.Join(dir, ".update.lock")
	unlock, err := tryLockUpdateLease(path)
	if errors.Is(err, errUpdateLockBusy) {
		return nil, fmt.Errorf("another update or deployment holds %s; try again when it finishes", path)
	}
	if err != nil {
		return nil, writableError(dir, err, u.programName)
	}
	return unlock, nil
}

func (u *updater) confirm(prompt string, yes bool) error {
	if yes {
		return nil
	}
	if !u.isInteractive {
		return fmt.Errorf("%s\nre-run with --yes to proceed without a prompt", prompt)
	}
	fmt.Fprintf(u.out, "%s Continue? [y/N] ", prompt)
	line, _ := bufio.NewReader(u.in).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return errors.New("cancelled")
}

// ---------------------------------------------------------------------------
// Commands

func (u *updater) update(ctx context.Context, opts updateOptions) error {
	binary, err := u.binaryPath()
	if err != nil {
		return err
	}
	installed := u.binaryVersion(ctx, binary)
	tag, err := u.resolveTag(ctx, opts.version)
	if err != nil {
		return err
	}

	fmt.Fprintf(u.out, "install    %s\n", binary)
	fmt.Fprintf(u.out, "installed  %s\n", displayVersion(installed))
	label := "available"
	if opts.version != "" {
		label = "requested"
	}
	fmt.Fprintf(u.out, "%-10s %s\n", label, tag)

	binaryCurrent := sameVersion(installed, tag)
	// Replacing a newer or unversioned development build requires --version.
	if refusal := latestWouldNotAdvance(installed, tag); opts.version == "" && !binaryCurrent && refusal != "" {
		if opts.check {
			fmt.Fprintf(u.out, "%s; '%s update' will not replace it (use '%s update --version %s' to install that release on purpose)\n", refusal, u.programName, u.programName, tag)
			return nil
		}
		return fmt.Errorf("not replacing %s: %s; run '%s update --version %s' to install that release on purpose", binary, refusal, u.programName, tag)
	}
	if opts.check {
		if binaryCurrent {
			fmt.Fprintln(u.out, "up to date")
		} else {
			fmt.Fprintf(u.out, "update available; run '%s update%s'\n", u.programName, versionFlag(opts.version, tag))
		}
		return nil
	}
	if binaryCurrent {
		fmt.Fprintf(u.out, "already at %s\n", tag)
		return nil
	}

	if err := u.confirm(fmt.Sprintf("Replace %s %s with %s.", binary, displayVersion(installed), tag), opts.yes); err != nil {
		return err
	}
	unlock, err := u.lockBinary(binary)
	if err != nil {
		return err
	}
	defer unlock()
	// Confirm the version observed before taking the lock for the backup label.
	if current := u.binaryVersion(ctx, binary); current != installed {
		return fmt.Errorf("%s changed from %s to %s while this update started; run it again", binary, displayVersion(installed), displayVersion(current))
	}
	staged, err := u.download(ctx, tag, filepath.Dir(binary))
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	stagedVersion := u.binaryVersion(ctx, staged)
	if stagedVersion == "" {
		if _, err := u.runBinary(ctx, staged, "--help"); err != nil {
			return fmt.Errorf("downloaded %s does not run on this machine: %w", u.assetName(tag), err)
		}
	} else if !sameVersion(stagedVersion, tag) {
		return fmt.Errorf("downloaded %s reports version %s, not %s", u.assetName(tag), stagedVersion, tag)
	}
	backup, err := u.backup(binary, installed)
	if err != nil {
		return err
	}
	if err := u.swap(staged, binary); err != nil {
		return fmt.Errorf("replace %s: %w", binary, err)
	}
	u.pruneBackups(binary)
	fmt.Fprintf(u.out, "updated %s to %s\n", binary, tag)
	fmt.Fprintf(u.out, "previous binary kept at %s; undo with '%s rollback'\n", backup, u.programName)
	return nil
}

// latestWouldNotAdvance explains why installing the latest release tag over
// installed would not be an upgrade, or returns "" when it would be. A binary
// that reports no version at all predates the version command and is always
// older than any release.
func latestWouldNotAdvance(installed, tag string) string {
	if strings.TrimSpace(installed) == "" {
		return ""
	}
	cmp, ok := compareReleaseVersions(installed, tag)
	switch {
	case !ok:
		return fmt.Sprintf("installed %s is a development build; latest release is %s", displayVersion(installed), tag)
	case cmp > 0:
		return fmt.Sprintf("installed %s is newer than the latest release %s", displayVersion(installed), tag)
	}
	return ""
}

func versionFlag(requested, tag string) string {
	if requested == "" {
		return ""
	}
	return " --version " + tag
}

func (u *updater) rollback(ctx context.Context, opts rollbackOptions) error {
	binary, err := u.binaryPath()
	if err != nil {
		return err
	}
	backups := u.listBackups(binary)
	if opts.list {
		if len(backups) == 0 {
			fmt.Fprintf(u.out, "no backups in %s\n", backupDir(binary))
			return nil
		}
		for _, b := range backups {
			fmt.Fprintf(u.out, "%-24s %s  %s\n", backupLabel(b), b.modTime.Format(time.RFC3339), b.path)
		}
		return nil
	}
	currentSHA, err := fileSHA256(binary)
	if err != nil {
		return err
	}
	var chosen *binaryBackup
	for i := range backups {
		b := backups[i]
		if opts.to != "" {
			if sameVersion(b.version, opts.to) || backupLabel(b) == opts.to {
				chosen = &b
				break
			}
			continue
		}
		if sum, err := fileSHA256(b.path); err == nil && sum != currentSHA {
			chosen = &b
			break
		}
	}
	if chosen == nil {
		if opts.to != "" {
			return fmt.Errorf("no kept backup for %s in %s; '%s rollback --list' shows what is kept, '%s update --version %s' installs a release", opts.to, backupDir(binary), u.programName, u.programName, opts.to)
		}
		return fmt.Errorf("no backup to roll back to in %s; '%s update' keeps the replaced binary there", backupDir(binary), u.programName)
	}
	if sum, err := fileSHA256(chosen.path); err == nil && sum == currentSHA {
		fmt.Fprintf(u.out, "%s is already installed\n", backupLabel(*chosen))
		return nil
	}
	installed := u.binaryVersion(ctx, binary)
	if err := u.confirm(fmt.Sprintf("Replace %s %s with the kept %s.", binary, displayVersion(installed), backupLabel(*chosen)), opts.yes); err != nil {
		return err
	}
	unlock, err := u.lockBinary(binary)
	if err != nil {
		return err
	}
	defer unlock()
	sum, err := fileSHA256(binary)
	if err != nil {
		return err
	}
	if sum != currentSHA {
		return fmt.Errorf("%s changed while this rollback started; run it again", binary)
	}
	file, err := os.CreateTemp(filepath.Dir(binary), ".subrouter.rollback.*")
	if err != nil {
		return writableError(filepath.Dir(binary), err, u.programName)
	}
	staged := file.Name()
	file.Close()
	defer os.Remove(staged)
	if err := copyFileAtomic(chosen.path, staged); err != nil {
		return err
	}
	if u.binaryVersion(ctx, staged) == "" {
		if _, err := u.runBinary(ctx, staged, "--help"); err != nil {
			return fmt.Errorf("backup %s does not run on this machine: %w", chosen.path, err)
		}
	}
	current, err := u.backup(binary, installed)
	if err != nil {
		return err
	}
	if err := u.swap(staged, binary); err != nil {
		return fmt.Errorf("rollback to %s failed: %w", backupLabel(*chosen), err)
	}
	u.pruneBackups(binary)
	fmt.Fprintf(u.out, "rolled back to %s; %s kept at %s\n", backupLabel(*chosen), displayVersion(installed), current)
	return nil
}
