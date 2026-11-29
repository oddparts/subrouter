package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// functionalCanaryTestLister prints every unittest id in the functional
// canary suite, relative to its module, so the Go test can run each one as a
// parallel subtest instead of the whole suite serially.
const functionalCanaryTestLister = `
import importlib.util, sys, unittest
spec = importlib.util.spec_from_file_location("functional_canary_tests", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
def walk(suite):
    for item in suite:
        if isinstance(item, unittest.TestSuite):
            yield from walk(item)
        else:
            yield item
for test in walk(unittest.defaultTestLoader.loadTestsFromModule(module)):
    print(test.id().split(".", 1)[1])
`

func TestLaunchAgentFunctionalCanaryRunner(t *testing.T) {
	requireDeployScriptTools(t, "python3")
	t.Parallel()
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	script := filepath.Join(repoRoot, "deploy", "macos", "tests", "run-functional-canary-test.py")
	python := mustLookPath(t, "python3")
	listing, err := exec.Command(python, "-c", functionalCanaryTestLister, script).CombinedOutput()
	if err != nil {
		t.Fatalf("list functional canary runner tests: %v\n%s", err, listing)
	}
	lines := strings.Split(strings.TrimSpace(string(listing)), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatal("functional canary runner suite has no tests")
	}
	// Each case spawns its own runner processes, uses its own temporary
	// directory, and takes run leases keyed by those private paths, so cases
	// are independent and can run concurrently. No case may assert on the
	// runner's shared per-user lease directory as a whole: every runner on
	// the machine writes there, including other tests in this package and
	// test runs in other checkouts, so nothing here can make it run alone.
	for _, name := range lines {
		if name == "" || strings.ContainsAny(name, " \t") {
			t.Fatalf("unexpected functional canary test listing line %q", name)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			command := exec.Command(python, script, name)
			configureTestProcessGroup(command)
			var output bytes.Buffer
			command.Stdout = &output
			command.Stderr = &output
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- command.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("functional canary runner test failed: %v\n%s", err, output.Bytes())
				}
				if !strings.Contains(output.String(), "Ran 1 test") {
					t.Fatalf("functional canary runner did not run exactly one test\n%s", output.Bytes())
				}
			case <-time.After(240 * time.Second):
				terminateTestProcessGroup(command)
				<-done
				t.Fatalf("functional canary runner test timed out\n%s", output.Bytes())
			}
		})
	}
}

func TestLaunchAgentFunctionalCanaryWrapperTimeoutKillsNestedRunner(t *testing.T) {
	t.Parallel()
	if !deployTestProcessGroupSupported() {
		t.Skip("nested functional-canary cleanup requires Unix process groups")
	}
	requireDeployScriptTools(t, "python3")
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	pidPath := filepath.Join(t.TempDir(), "nested.pid")
	command := exec.Command(
		mustLookPath(t, "python3"),
		filepath.Join(repoRoot, "deploy", "macos", "tests", "run-functional-canary-test.py"),
	)
	command.Env = append(os.Environ(), "SUBROUTER_CANARY_WRAPPER_TIMEOUT_PID_FILE="+pidPath)
	configureTestProcessGroup(command)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var nestedPID int
	for time.Now().Before(deadline) {
		body, err := os.ReadFile(pidPath)
		if err == nil {
			nestedPID, err = strconv.Atoi(strings.TrimSpace(string(body)))
			if err == nil && nestedPID > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if nestedPID <= 0 {
		terminateTestProcessGroup(command)
		_, _ = command.Process.Wait()
		t.Fatal("timeout fixture did not publish its nested runner PID")
	}
	terminateTestProcessGroup(command)
	_, _ = command.Process.Wait()
	if processExistsForDeployTest(nestedPID) {
		t.Fatalf("nested runner PID %d survived wrapper timeout cleanup", nestedPID)
	}
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("look up %s: %v", name, err)
	}
	return path
}

func requireDeployScriptTools(t *testing.T, names ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX deployment scripts are not runnable on Windows")
	}
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is required for this deployment-script test", name)
		}
	}
}
