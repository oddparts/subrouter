package antigravity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"oddparts.dev/subrouter/account"
	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/storepath"
)

// ErrManagedIdentityExists is returned without credential material when an
// import would place one OAuth identity under multiple routing labels.
var ErrManagedIdentityExists = errors.New("this Antigravity OAuth identity already exists under another managed profile")

// oauthTokenURL is a variable so tests can point the refresh at a stub server.
var oauthTokenURL = "https://oauth2.googleapis.com/token"

type oauthClient struct {
	id     string
	secret string
}

func oauthClientFromEnv() (oauthClient, bool) {
	client := oauthClient{
		id:     strings.TrimSpace(os.Getenv("SUBROUTER_ANTIGRAVITY_CLIENT_ID")),
		secret: strings.TrimSpace(os.Getenv("SUBROUTER_ANTIGRAVITY_CLIENT_SECRET")),
	}
	return client, client.id != "" && client.secret != ""
}

// tokenResponse is Google's OAuth2 token-endpoint response.
type tokenResponse struct {
	AccessToken string `json:"access_token"`
	// RefreshToken is only returned when Google rotates it. Google does not
	// rotate on every refresh, so an empty value means keep the existing one
	// rather than that the credential lost its refresh token.
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	ExpiresIn    int64  `json:"expires_in"`
}

// RefreshCredential uses the account's client binding or the configured OAuth client.
func RefreshCredential(ctx context.Context, client *http.Client, credential CredentialInfo, now time.Time) (CredentialInfo, error) {
	if strings.TrimSpace(credential.RefreshToken) == "" {
		return credential, errors.New("Antigravity credential has no refresh token")
	}
	oauth := oauthClient{
		id:     strings.TrimSpace(credential.OAuthClientID),
		secret: strings.TrimSpace(credential.OAuthClientSecret),
	}
	if oauth.id == "" && oauth.secret == "" {
		oauth, _ = oauthClientFromEnv()
	}
	if oauth.id == "" || oauth.secret == "" {
		return credential, errors.New("no Antigravity OAuth client available: supply both client fields or configure SUBROUTER_ANTIGRAVITY_CLIENT_ID and SUBROUTER_ANTIGRAVITY_CLIENT_SECRET")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	form := url.Values{
		"client_id":     {oauth.id},
		"client_secret": {oauth.secret},
		"grant_type":    {"refresh_token"},
		"refresh_token": {credential.RefreshToken},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return credential, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	requestClient := *client
	requestClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	res, err := requestClient.Do(req)
	if err != nil {
		return credential, err
	}
	defer func() { _ = res.Body.Close() }()
	body, copyErr := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if copyErr != nil {
		return credential, copyErr
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var rejection struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &rejection)
		return credential, fmt.Errorf("Antigravity OAuth refresh failed: %s (error=%s)", res.Status, rejection.Error)
	}
	var parsed tokenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return credential, fmt.Errorf("Antigravity OAuth refresh returned an undecodable body: %w", err)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return credential, fmt.Errorf("Antigravity OAuth refresh returned no access token")
	}
	refreshed := credential
	refreshed.OAuthClientID = oauth.id
	refreshed.OAuthClientSecret = oauth.secret
	refreshed.AccessToken = parsed.AccessToken
	if strings.TrimSpace(parsed.RefreshToken) != "" {
		refreshed.RefreshToken = parsed.RefreshToken
	}
	if strings.TrimSpace(parsed.IDToken) != "" {
		refreshed.IDToken = parsed.IDToken
	}
	if strings.TrimSpace(parsed.TokenType) != "" {
		refreshed.TokenType = parsed.TokenType
	}
	if strings.TrimSpace(parsed.Scope) != "" {
		refreshed.Scope = parsed.Scope
	}
	if parsed.ExpiresIn > 0 {
		refreshed.ExpiresAt = now.Add(time.Duration(parsed.ExpiresIn) * time.Second).UTC()
	} else {
		refreshed.ExpiresAt = time.Time{}
	}
	return refreshed, nil
}

const (
	managedIDPrefix      = "antigravity-subscription:"
	maxManagedLabelBytes = 160
	maxGrantFingerprints = 16
)

// Store holds enrolled Antigravity OAuth profiles.
type Store struct {
	// ManagedDir holds Subrouter-owned OAuth profiles. Empty uses the portable
	// Subrouter state directory.
	ManagedDir string
	// RefreshTransaction serializes managed refresh writes with add/remove and
	// overlapping supervisor generations.
	RefreshTransaction func(context.Context, func() error) error
	mu                 sync.Mutex
	refreshCredential  func(context.Context, *http.Client, CredentialInfo, time.Time) (CredentialInfo, error)
}

// ServingStore returns the managed Antigravity account store for the proxy.
func ServingStore() *Store {
	return &Store{}
}

func (s *Store) managedDir() string {
	if strings.TrimSpace(s.ManagedDir) != "" {
		return filepath.Clean(s.ManagedDir)
	}
	return filepath.Join(storepath.StateDir(), "antigravity")
}

// ManagedAccountID validates a user-facing label and returns its routing ID.
func ManagedAccountID(label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", errors.New("Antigravity account label is required")
	}
	if len(label) > maxManagedLabelBytes {
		return "", fmt.Errorf("Antigravity account label must be at most %d bytes", maxManagedLabelBytes)
	}
	if strings.HasPrefix(strings.ToLower(label), managedIDPrefix) {
		return "", fmt.Errorf("Antigravity account label must not start with reserved prefix %q", managedIDPrefix)
	}
	for _, r := range label {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return "", errors.New("Antigravity account label contains a control character")
		}
	}
	return managedIDPrefix + strings.ToLower(label), nil
}

// IsManagedAccountID reports whether id belongs to Subrouter's managed AGY profiles.
func IsManagedAccountID(id string) bool {
	_, ok := managedAccountLabel(id)
	return ok
}

func managedAccountLabel(id string) (string, bool) {
	if !strings.HasPrefix(id, managedIDPrefix) {
		return "", false
	}
	label := strings.TrimPrefix(id, managedIDPrefix)
	canonical, err := ManagedAccountID(label)
	return label, err == nil && canonical == id
}

func managedFilename(id string) (string, error) {
	label, ok := managedAccountLabel(id)
	if !ok {
		return "", fmt.Errorf("%q is not a managed Antigravity account", id)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(label)) + ".json", nil
}

func managedAccountID(filename string) (string, bool) {
	if filepath.Ext(filename) != ".json" {
		return "", false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSuffix(filename, ".json"))
	if err != nil {
		return "", false
	}
	id, err := ManagedAccountID(string(decoded))
	return id, err == nil
}

type managedCredentialFile struct {
	Version              int            `json:"version"`
	Label                string         `json:"label"`
	IdentityFingerprint  string         `json:"identity_fingerprint,omitempty"`
	IdentityFingerprints []string       `json:"identity_fingerprints,omitempty"`
	Credential           CredentialInfo `json:"credential"`
}

func (s *Store) managedCredentialPath(id string) (string, error) {
	filename, err := managedFilename(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.managedDir(), filename), nil
}

// Provider implements the proxy's OAuth account source.
func (*Store) Provider() account.Provider {
	return account.ProviderAntigravity
}

// ListAccounts returns readable managed profiles. AccountInventoryIDs also
// counts profiles whose credentials cannot be read.
func (s *Store) ListAccounts(_ context.Context) ([]account.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []account.Account
	var listErrors []error
	entries, err := os.ReadDir(s.managedDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		id, valid := managedAccountID(entry.Name())
		if entry.IsDir() || !valid {
			continue
		}
		canonical, _ := managedFilename(id)
		if entry.Name() != canonical {
			listErrors = append(listErrors, fmt.Errorf("ignore noncanonical managed Antigravity credential for %s", id))
			continue
		}
		stored, ok, readErr := readManagedCredential(filepath.Join(s.managedDir(), entry.Name()))
		if readErr != nil {
			listErrors = append(listErrors, fmt.Errorf("read managed Antigravity account %s: %w", id, readErr))
			continue
		}
		if ok {
			result = append(result, credentialAccount(id, stored.Label, stored.Credential))
		}
	}
	return result, errors.Join(listErrors...)
}

// RefreshAccount persists the complete refresh chain in a single transaction.
func (s *Store) RefreshAccount(ctx context.Context, client *http.Client, acct account.Account) (account.Account, error) {
	path, err := s.managedCredentialPath(acct.ID)
	if err != nil {
		return acct, errors.New("Antigravity accounts must be enrolled with 'sr agy add <label> --credential-file <path>'")
	}
	var result account.Account
	refresh := func() error {
		refreshNow := time.Now()
		stored, ok, err := readManagedCredential(path)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("managed Antigravity credential %q is missing", acct.ID)
		}
		if stored.Credential.NeedsRefresh(refreshNow) {
			previous := stored.Credential
			refreshed, err := s.refresh(ctx, client, stored.Credential, refreshNow)
			if err != nil {
				return err
			}
			stored.IdentityFingerprints = canonicalGrantFingerprints(append([]string{
				credentialGrantFingerprint(previous), credentialGrantFingerprint(refreshed),
			}, managedGrantFingerprints(stored)...))
			stored.IdentityFingerprint = ""
			stored.Credential = refreshed
			if err := writeManagedCredential(path, stored); err != nil {
				return fmt.Errorf("persist refreshed Antigravity credential: %w", err)
			}
		}
		result = credentialAccount(acct.ID, stored.Label, stored.Credential)
		return nil
	}
	if s.RefreshTransaction != nil {
		err = s.RefreshTransaction(ctx, refresh)
	} else {
		s.mu.Lock()
		defer s.mu.Unlock()
		err = refresh()
	}
	if err != nil {
		return acct, err
	}
	return result, nil
}

// FetchUsageIdentity fetches telemetry using the managed account's OAuth token.
func (s *Store) FetchUsageIdentity(ctx context.Context, client *http.Client, acct account.Account) (string, string, []accounts.UsageWindow, error) {
	details, err := FetchUsage(ctx, client, acct.Token, time.Now())
	plan := details.Plan
	if plan == "" {
		plan = "subscription"
	}
	return details.Email, plan, details.Windows, err
}

// FetchUsage keeps Store compatible with generic OAuth usage consumers. Status
// callers use FetchUsageIdentity so a provider-verified email can be rendered.
func (s *Store) FetchUsage(ctx context.Context, client *http.Client, acct account.Account) (string, []accounts.UsageWindow, error) {
	_, plan, windows, err := s.FetchUsageIdentity(ctx, client, acct)
	return plan, windows, err
}

func (s *Store) refresh(ctx context.Context, client *http.Client, credential CredentialInfo, now time.Time) (CredentialInfo, error) {
	if s.refreshCredential != nil {
		return s.refreshCredential(ctx, client, credential, now)
	}
	return RefreshCredential(ctx, client, credential, now)
}

func credentialAccount(id, label string, credential CredentialInfo) account.Account {
	return account.Account{
		ID:       id,
		Provider: account.ProviderAntigravity,
		AuthMode: account.AuthModeOAuth,
		Label:    label,
		Token:    credential.AccessToken,
		Source:   "subrouter managed Antigravity credential",
	}
}

func readManagedCredential(path string) (managedCredentialFile, bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return managedCredentialFile{}, false, nil
	}
	if err != nil {
		return managedCredentialFile{}, false, err
	}
	if !info.Mode().IsRegular() {
		return managedCredentialFile{}, false, errors.New("managed Antigravity credential is not a regular file")
	}
	if info.Size() > 64<<10 {
		return managedCredentialFile{}, false, errors.New("managed Antigravity credential is too large")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return managedCredentialFile{}, false, err
	}
	var stored managedCredentialFile
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&stored); err != nil {
		return managedCredentialFile{}, false, fmt.Errorf("decode managed Antigravity credential: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return managedCredentialFile{}, false, errors.New("managed Antigravity credential has trailing data")
	}
	if stored.Version != 1 || strings.TrimSpace(stored.Label) == "" ||
		strings.TrimSpace(stored.Credential.RefreshToken) == "" {
		return managedCredentialFile{}, false, errors.New("managed Antigravity credential is incomplete")
	}
	return stored, true, nil
}

func writeManagedCredential(path string, stored managedCredentialFile) error {
	stored.Version = 1
	body, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".antigravity-credential-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replaceManagedCredentialFile(tmp.Name(), path); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		directory, err := os.Open(dir)
		if err != nil {
			return err
		}
		if err := directory.Sync(); err != nil {
			_ = directory.Close()
			return err
		}
		return directory.Close()
	}
	return nil
}

// SaveManagedCredential imports one independently refreshable account.
func (s *Store) SaveManagedCredential(label string, credential CredentialInfo) (account.Account, error) {
	return s.SaveManagedCredentialFromGrant(label, credential, credential)
}

// SaveManagedCredentialFromGrant persists a validated credential while
// anchoring duplicate detection to the refresh grant submitted for enrollment.
// JWT claims are intentionally ignored: account import accepts bearer material,
// not an independently verified Google identity assertion.
func (s *Store) SaveManagedCredentialFromGrant(label string, credential, grant CredentialInfo) (account.Account, error) {
	display := strings.TrimSpace(label)
	id, err := ManagedAccountID(display)
	if err != nil {
		return account.Account{}, err
	}
	if strings.TrimSpace(credential.AccessToken) == "" || strings.TrimSpace(credential.RefreshToken) == "" {
		return account.Account{}, errors.New("Antigravity OAuth credential is incomplete")
	}
	path, err := s.managedCredentialPath(id)
	if err != nil {
		return account.Account{}, err
	}
	fingerprint := credentialGrantFingerprint(grant)
	fingerprints := []string{fingerprint, credentialGrantFingerprint(credential)}
	if existing, ok, readErr := readManagedCredential(path); readErr != nil {
		return account.Account{}, readErr
	} else if ok {
		fingerprints = append(fingerprints, managedGrantFingerprints(existing)...)
	}
	fingerprints = canonicalGrantFingerprints(fingerprints)
	entries, err := os.ReadDir(s.managedDir())
	if err != nil && !os.IsNotExist(err) {
		return account.Account{}, err
	}
	for _, entry := range entries {
		existingID, valid := managedAccountID(entry.Name())
		if entry.IsDir() || !valid || existingID == id {
			continue
		}
		existing, ok, readErr := readManagedCredential(filepath.Join(s.managedDir(), entry.Name()))
		if readErr != nil {
			return account.Account{}, fmt.Errorf("check existing managed Antigravity identities: %w", readErr)
		}
		if ok {
			for _, known := range managedGrantFingerprints(existing) {
				if subtleCredentialFingerprintEqual(fingerprint, known) {
					return account.Account{}, ErrManagedIdentityExists
				}
			}
		}
	}
	stored := managedCredentialFile{Version: 1, Label: display, IdentityFingerprints: fingerprints, Credential: credential}
	if err := writeManagedCredential(path, stored); err != nil {
		return account.Account{}, err
	}
	return credentialAccount(id, display, credential), nil
}

func managedGrantFingerprints(stored managedCredentialFile) []string {
	fingerprints := append([]string(nil), stored.IdentityFingerprints...)
	if stored.IdentityFingerprint != "" {
		fingerprints = append(fingerprints, stored.IdentityFingerprint)
	}
	if stored.Credential.RefreshToken != "" {
		fingerprints = append(fingerprints, credentialGrantFingerprint(stored.Credential))
	}
	return canonicalGrantFingerprints(fingerprints)
}

func canonicalGrantFingerprints(input []string) []string {
	capacity := len(input)
	if capacity > maxGrantFingerprints {
		capacity = maxGrantFingerprints
	}
	result := make([]string, 0, capacity)
	for _, candidate := range input {
		if candidate == "" {
			continue
		}
		duplicate := false
		for _, existing := range result {
			if subtleCredentialFingerprintEqual(candidate, existing) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			result = append(result, candidate)
			if len(result) == maxGrantFingerprints {
				break
			}
		}
	}
	return result
}

func credentialGrantFingerprint(credential CredentialInfo) string {
	digest := sha256.Sum256([]byte("subrouter-antigravity-refresh-grant-v1\x00" + credential.RefreshToken))
	return hex.EncodeToString(digest[:])
}

func subtleCredentialFingerprintEqual(left, right string) bool {
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}

func (s *Store) ReadManagedCredential(label string) (CredentialInfo, bool, error) {
	id, err := ManagedAccountID(label)
	if err != nil {
		return CredentialInfo{}, false, err
	}
	path, err := s.managedCredentialPath(id)
	if err != nil {
		return CredentialInfo{}, false, err
	}
	stored, ok, err := readManagedCredential(path)
	return stored.Credential, ok, err
}

func (s *Store) ManagedAccountExists(label string) (bool, error) {
	id, err := ManagedAccountID(label)
	if err != nil {
		return false, err
	}
	path, err := s.managedCredentialPath(id)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil && !info.IsDir(), err
}

func (s *Store) RemoveManagedAccount(label string) (account.Account, bool, error) {
	id, err := ManagedAccountID(label)
	if err != nil {
		return account.Account{}, false, err
	}
	path, err := s.managedCredentialPath(id)
	if err != nil {
		return account.Account{}, false, err
	}
	stored, ok, readErr := readManagedCredential(path)
	if !ok && readErr == nil {
		return account.Account{}, false, nil
	}
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return account.Account{}, false, nil
		}
		return account.Account{}, false, err
	}
	labelOut := strings.TrimSpace(label)
	credential := CredentialInfo{}
	if readErr == nil {
		labelOut, credential = stored.Label, stored.Credential
	}
	return credentialAccount(id, labelOut, credential), true, nil
}

func (s *Store) AccountInventoryIDs(_ context.Context) ([]string, error) {
	entries, err := os.ReadDir(s.managedDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if !entry.IsDir() {
			if id, ok := managedAccountID(entry.Name()); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

func (s *Store) AccountInventoryCount(ctx context.Context) (int, error) {
	ids, err := s.AccountInventoryIDs(ctx)
	return len(ids), err
}
