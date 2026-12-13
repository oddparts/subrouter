package main

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoteHelpDocumentsRenameAndLegacyServerForm(t *testing.T) {
	help := srRemoteHelp("sr remote")
	if !strings.Contains(help, "rename <old> <new>") {
		t.Fatalf("remote help missing rename:\n%s", help)
	}
	if !strings.Contains(srHelp, "legacy") {
		t.Fatalf("sr help does not identify the legacy server form:\n%s", srHelp)
	}
}

func TestBuiltInRemoteNamesCannotBeAddedOrRenamed(t *testing.T) {
	store := srServerStore{Path: filepath.Join(t.TempDir(), "servers.json")}
	runner := srRunner{program: "sr", out: io.Discard, errOut: io.Discard}
	for _, name := range []string{"local", "cmux", "cmux-local", "local-egress"} {
		if err := runner.serverAdd(store, []string{name, "--url", "https://example.com"}); err == nil {
			t.Fatalf("built-in remote %q was added", name)
		}
	}
	if err := runner.serverAdd(store, []string{"team", "--url", "https://example.com"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"local", "cmux", "cmux-local", "local-egress"} {
		if err := runner.serverRename(store, "team", name); err == nil {
			t.Fatalf("server was renamed to built-in remote %q", name)
		}
	}
}
