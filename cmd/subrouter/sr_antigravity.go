package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	baseaccount "oddparts.dev/subrouter/account"
	agentantigravity "oddparts.dev/subrouter/internal/agents/antigravity"
	"oddparts.dev/subrouter/internal/proxy"
)

const antigravityManagementHelp = `Usage: sr agy add <label> --credential-file <path>
       sr agy list
       sr agy remove <label>

Enroll a Google OAuth credential from a file into the selected pool.
Use 'sr status' for quota and plain 'agy' for inference.
`

func (r srRunner) antigravityManage(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(r.out, antigravityManagementHelp)
		return nil
	}
	store := &agentantigravity.Store{}
	switch args[0] {
	case "add", "import":
		grant, err := antigravityEnrollmentGrant(args)
		if err != nil {
			return err
		}
		credential, err := agentantigravity.RefreshCredential(ctx, r.client, grant, time.Now())
		if err != nil {
			return fmt.Errorf("validate Antigravity OAuth credential: %w", err)
		}
		var acct baseaccount.Account
		err = proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
			var saveErr error
			acct, saveErr = store.SaveManagedCredentialFromGrant(args[1], credential, grant)
			return saveErr == nil, saveErr
		})
		if err != nil {
			return fmt.Errorf("publish managed Antigravity credential: %w", err)
		}
		fmt.Fprintf(r.out, "Added isolated Antigravity account: %s. Run: sr status\n", acct.ID)
		return nil
	case "list", "ls":
		accounts, err := store.ListAccounts(ctx)
		if err != nil {
			return err
		}
		if len(accounts) == 0 {
			fmt.Fprintln(r.out, "No isolated Antigravity accounts configured.")
			return nil
		}
		for _, acct := range accounts {
			fmt.Fprintf(r.out, "%s (%s)\n", acct.Label, acct.ID)
		}
		return nil
	case "remove", "rm":
		if len(args) != 2 {
			return fmt.Errorf("usage: sr agy remove <label>")
		}
		var removed bool
		err := proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
			_, ok, removeErr := store.RemoveManagedAccount(args[1])
			removed = ok
			return ok, removeErr
		})
		if err != nil {
			return err
		}
		if !removed {
			return fmt.Errorf("no managed Antigravity account found matching %q", args[1])
		}
		fmt.Fprintf(r.out, "Removed Antigravity account %q.\n", strings.TrimSpace(args[1]))
		return nil
	default:
		return fmt.Errorf("unknown Antigravity account command %q; use add, list, or remove to manage accounts, or use plain agy as the harness", args[0])
	}
}

func (r srRunner) antigravityRemote(ctx context.Context, server srServerConfig, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(r.out, antigravityManagementHelp)
		fmt.Fprintf(r.out, "Managed profiles are stored on server %s.\n", server.Name)
		return nil
	}
	switch args[0] {
	case "add", "import":
		grant, err := antigravityEnrollmentGrant(args)
		if err != nil {
			return err
		}
		credential, err := agentantigravity.RefreshCredential(ctx, r.client, grant, time.Now())
		if err != nil {
			return fmt.Errorf("validate Antigravity OAuth credential: %w", err)
		}
		credential = antigravityRemoteImportCredential(credential, grant)
		if err := r.uploadServerAntigravityAccount(ctx, server, args[1], credential); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "Added isolated Antigravity account %q to server %s. Run: sr status\n", strings.TrimSpace(args[1]), server.Name)
		return nil
	case "list", "ls":
		all, err := r.fetchServerAccounts(ctx, server)
		if err != nil {
			return err
		}
		found := false
		for _, acct := range all {
			if acct.Provider == baseaccount.ProviderAntigravity && acct.AuthMode == baseaccount.AuthModeOAuth &&
				agentantigravity.IsManagedAccountID(acct.ID) {
				found = true
				fmt.Fprintf(r.out, "%s (%s)\n", acct.Label, acct.ID)
			}
		}
		if !found {
			fmt.Fprintln(r.out, "No isolated Antigravity accounts configured on the selected server.")
		}
		return nil
	case "remove", "rm":
		if len(args) != 2 {
			return fmt.Errorf("usage: sr agy remove <label>")
		}
		if err := r.removeServerAntigravityAccount(ctx, server, args[1]); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "Removed Antigravity account %q from server %s.\n", strings.TrimSpace(args[1]), server.Name)
		return nil
	default:
		return fmt.Errorf("unknown Antigravity command %q; use add, list, or remove", args[0])
	}
}

func antigravityEnrollmentGrant(args []string) (agentantigravity.CredentialInfo, error) {
	if len(args) != 4 || args[2] != "--credential-file" || args[3] == "" {
		return agentantigravity.CredentialInfo{}, fmt.Errorf("usage: sr agy add <label> --credential-file <path>")
	}
	file, err := os.Open(args[3])
	if err != nil {
		return agentantigravity.CredentialInfo{}, fmt.Errorf("open Antigravity credential file: %w", err)
	}
	defer file.Close()
	const maxCredentialBytes = 64 << 10
	body, err := io.ReadAll(io.LimitReader(file, maxCredentialBytes+1))
	if err != nil {
		return agentantigravity.CredentialInfo{}, fmt.Errorf("read Antigravity credential file: %w", err)
	}
	if len(body) > maxCredentialBytes {
		return agentantigravity.CredentialInfo{}, fmt.Errorf("Antigravity credential file exceeds %d bytes", maxCredentialBytes)
	}
	return agentantigravity.ParseCredential(body, "Antigravity credential file", time.Now())
}

func antigravityRemoteImportCredential(prepared, original agentantigravity.CredentialInfo) agentantigravity.CredentialInfo {
	// Preserve the submitted grant for server-side duplicate detection while
	// carrying the OAuth client binding used during local validation. The
	// server independently refresh-attests this original grant before storage.
	prepared.RefreshToken = original.RefreshToken
	return prepared
}
