package main

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerHelpDocumentsRenameAndRemoteAlias(t *testing.T) {
	help := srServerHelp("sr remote")
	if !strings.Contains(help, "rename <old> <new>") {
		t.Fatalf("remote help missing rename:\n%s", help)
	}
	if !strings.Contains(srHelp, "Alias for sr server") {
		t.Fatalf("sr help does not identify the remote alias:\n%s", srHelp)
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
