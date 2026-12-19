package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
)

const (
	localServingStoreSchemaV1 = "subrouter.local-serving-store/v1"
	localServingStoreSchema   = "subrouter.local-serving-store/v2"
)

type localServingStoreBinding struct {
	Schema                  string `json:"schema"`
	AccountsDir             string `json:"accounts_dir"`
	LocalDataSocket         string `json:"local_data_socket,omitempty"`
	LocalDataSocketIdentity string `json:"local_data_socket_identity,omitempty"`
}

func localServingStoreBindingPath(store accounts.CodexStore) string {
	return filepath.Join(store.StoreDir(), ".local-serving-store.json")
}

// localServingStore respects an existing binding during upgrades. An explicit
// state directory takes precedence.
func localServingStore(store accounts.CodexStore) (accounts.CodexStore, error) {
	binding, found, err := readLocalServingStoreBinding(store)
	if err != nil || !found {
		return store, err
	}
	return accounts.CodexStore{Dir: binding.AccountsDir}, nil
}

func readLocalServingStoreBinding(store accounts.CodexStore) (localServingStoreBinding, bool, error) {
	if explicitLocalStateAuthority() {
		return localServingStoreBinding{}, false, nil
	}
	path := localServingStoreBindingPath(store)
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return localServingStoreBinding{}, false, nil
	}
	if err != nil {
		return localServingStoreBinding{}, false, fmt.Errorf("inspect local serving-store binding: %w", err)
	}
	if _, err := validatePrivateLocalServingStorePath(filepath.Dir(path), true); err != nil {
		return localServingStoreBinding{}, false, fmt.Errorf("validate local serving-store binding directory: %w", err)
	}
	file, err := openPrivateLocalServingStoreBinding(path)
	if err != nil {
		return localServingStoreBinding{}, false, fmt.Errorf("open local serving-store binding: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() > 4096 {
		return localServingStoreBinding{}, false, errors.New("local serving-store binding is too large")
	}
	var binding localServingStoreBinding
	decoder := json.NewDecoder(io.LimitReader(file, 4097))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&binding); err != nil {
		return localServingStoreBinding{}, false, fmt.Errorf("decode local serving-store binding: %w", err)
	}
	if err := ensureLocalServingStoreJSONEOF(decoder); err != nil {
		return localServingStoreBinding{}, false, fmt.Errorf("decode local serving-store binding: %w", err)
	}
	accountsDir := filepath.Clean(strings.TrimSpace(binding.AccountsDir))
	if (binding.Schema != localServingStoreSchema && binding.Schema != localServingStoreSchemaV1) || !filepath.IsAbs(accountsDir) || accountsDir == string(filepath.Separator) {
		return localServingStoreBinding{}, false, errors.New("local serving-store binding is invalid")
	}
	socket := strings.TrimSpace(binding.LocalDataSocket)
	socketIdentity := strings.TrimSpace(binding.LocalDataSocketIdentity)
	if (binding.Schema == localServingStoreSchemaV1 && (socket != "" || socketIdentity != "")) || (binding.Schema == localServingStoreSchema && (socket == "" || socketIdentity == "")) {
		return localServingStoreBinding{}, false, errors.New("local serving-store binding has an invalid schema/socket combination")
	}
	if socket != "" {
		canonicalSocket, err := validatePrivateLocalDataSocket(socket)
		if err != nil || canonicalSocket != socket {
			return localServingStoreBinding{}, false, errors.New("local serving data socket must be an existing canonical private socket")
		}
		binding.LocalDataSocket = canonicalSocket
		currentIdentity, err := localDataSocketIdentity(canonicalSocket)
		if err != nil || currentIdentity != socketIdentity {
			return localServingStoreBinding{}, false, errors.New("local serving data socket identity does not match its binding")
		}
		binding.LocalDataSocketIdentity = socketIdentity
	}
	canonicalAccountsDir, err := validatePrivateLocalServingStorePath(accountsDir, true)
	if err != nil || canonicalAccountsDir != accountsDir {
		return localServingStoreBinding{}, false, errors.New("local serving account store must be an existing canonical private directory")
	}
	if binding.Schema == localServingStoreSchemaV1 {
		authorityKey, err := openPrivateLocalServingStoreBinding(filepath.Join(filepath.Dir(accountsDir), ".store-authority-key"))
		if err != nil {
			return localServingStoreBinding{}, false, fmt.Errorf("validate local serving-store authority key: %w", err)
		}
		_ = authorityKey.Close()
	}
	binding.AccountsDir = accountsDir
	return binding, true, nil
}

func ensureLocalServingStoreJSONEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}
