package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var ErrProfileRenameConflict = errors.New("Claude profile rename conflicts with an existing profile")
var ErrProfileRenameNotFound = errors.New("Claude profile rename target not found")

// RenameProfileContext keeps the credential directory stable and calls prepare
// under the registry lock before committing the rename.
func (s Store) RenameProfileContext(ctx context.Context, from, to, expectedDir string, prepare func(Profile) error) (Profile, error) {
	if err := ValidateProfileNameAllowEmail(from); err != nil {
		return Profile{}, err
	}
	if err := ValidateProfileNameAllowEmail(to); err != nil {
		return Profile{}, err
	}
	if !safeProfileDir(expectedDir) {
		return Profile{}, errors.New("invalid Claude profile rename directory")
	}
	// A refresh must persist a consumed grant under the original name.
	refreshLock, err := lockProfileRefresh(ctx, s.PreferredInstancePath(filepath.Join(s.InstancesDir(), expectedDir)))
	if err != nil {
		return Profile{}, err
	}
	defer refreshLock.Close()
	lock, err := lockProfileRegistryContext(ctx, s.ProfilesPath())
	if err != nil {
		return Profile{}, err
	}
	defer lock.Close()
	body, err := os.ReadFile(s.ProfilesPath())
	if err != nil {
		return Profile{}, err
	}
	var data profilesFile
	if err := json.Unmarshal(body, &data); err != nil {
		return Profile{}, err
	}
	profile, found := data.Profiles[from]
	if !found {
		// A durable rename intent can replay after the registry commit.
		if current, ok := data.Profiles[to]; prepare == nil && ok && resolvedClaudeProfileInstanceDir(to, current) == expectedDir {
			return current, s.syncProfilesDirectory()
		}
		return Profile{}, ErrProfileRenameNotFound
	}
	if resolvedClaudeProfileInstanceDir(from, profile) != expectedDir {
		return Profile{}, fmt.Errorf("%w: source directory changed", ErrProfileRenameConflict)
	}
	for name := range data.Profiles {
		if name != from && strings.EqualFold(name, to) {
			return Profile{}, ErrProfileRenameConflict
		}
	}
	if from == to {
		return profile, nil
	}
	if prepare != nil {
		if err := prepare(profile); err != nil {
			return Profile{}, err
		}
	}
	delete(data.Profiles, from)
	profile.Name = to
	profile.Dir = expectedDir
	data.Profiles[to] = profile
	if data.Active == from {
		data.Active = to
	}
	if err := s.writeProfiles(data); err != nil {
		return Profile{}, err
	}
	return profile, nil
}
