package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/fsutil"
)

const (
	v2ModelNamesFile      = ".v2-model-names.json"
	v2ModelNamesLock      = ".v2-model-names.lock"
	v2ModelNamesVersion   = 1
	v2ModelNameMaxLength  = 256
	v2ModelNameMaxEntries = 8192
)

type v2ModelNames struct {
	dir    string
	mu     sync.Mutex
	data   v2ModelNamesData
	loaded bool
}

type v2ModelNamesData struct {
	Version int               `json:"version"`
	Names   map[string]string `json:"names"`
	Aliases map[string]string `json:"aliases"`
}

type v2ModelNameInput struct {
	publisher string
	wireID    string
	aliases   []string
}

type v2NamedModel struct {
	id      string
	aliases []string
}

func newV2ModelNames(dir string) *v2ModelNames {
	dir = strings.TrimSpace(dir)
	return &v2ModelNames{dir: dir, data: emptyV2ModelNamesData(), loaded: dir == ""}
}

func piModelPublisher(route claudeCodeRoute) string {
	provider := accountProviderFor(accountProviderOrCodex(accounts.Account{Provider: route.AccountProvider}))
	switch provider.Family() {
	case accounts.ProviderAntigravity, accounts.ProviderGemini:
		return googleRouteName
	case accounts.ProviderQwen:
		return "qwen"
	case accounts.ProviderCodex:
		if route.AuthMode == accounts.AuthModeAPIKey {
			return "openai"
		}
		return "codex"
	default:
		return string(provider)
	}
}

func v2CanonicalModelID(publisher, wireID string) string {
	if publisher == "qwen" && (wireID == "qwen4-max-preview" || wireID == "qwen4.0-max-preview") {
		return "qwen4-max"
	}
	return wireID
}

func v2ModelPublisherPriority(publisher string) int {
	for i, name := range []string{"codex", "openai", "qwen-oauth", "kimi", "zai", "openrouter", "deepseek", "together", "fireworks", "opencode-zen", "grok", "qwen", "qwen-token", "claude", "antigravity"} {
		if publisher == name {
			return i
		}
	}
	return 100
}

func emptyV2ModelNamesData() v2ModelNamesData {
	return v2ModelNamesData{Version: v2ModelNamesVersion, Names: map[string]string{}, Aliases: map[string]string{}}
}

func (s *v2ModelNames) assign(inputs []v2ModelNameInput) ([]v2NamedModel, error) {
	if s == nil {
		return nil, errors.New("v2 model name store is unavailable")
	}
	unique := make([]v2ModelNameInput, 0)
	keys := make([]string, 0)
	bases := make([]string, 0)
	byKey := map[string]int{}
	indexes := make([]int, len(inputs))
	for i, input := range inputs {
		item, err := normalizeV2ModelNameInput(input)
		if err != nil {
			return nil, err
		}
		key := v2ModelNameSourceKey(item.publisher, item.wireID)
		index, ok := byKey[key]
		if !ok {
			if len(unique) >= v2ModelNameMaxEntries {
				return nil, errors.New("model catalog exceeds its entry limit")
			}
			index = len(unique)
			byKey[key] = index
			unique = append(unique, item)
			keys = append(keys, key)
			bases = append(bases, item.wireID)
		} else {
			unique[index].aliases = append(unique[index].aliases, item.aliases...)
		}
		indexes[i] = index
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []v2NamedModel
	var err error
	if s.dir == "" {
		data := cloneV2ModelNamesData(s.data)
		out, err = assignV2ModelNames(&data, unique, keys, bases)
		if err == nil {
			s.data = data
			s.loaded = true
		}
	} else {
		out, err = s.assignPersistent(unique, keys, bases)
	}
	if err != nil {
		return nil, err
	}
	return expandV2NamedModels(out, indexes), nil
}

func expandV2NamedModels(unique []v2NamedModel, indexes []int) []v2NamedModel {
	out := make([]v2NamedModel, len(indexes))
	for i, index := range indexes {
		out[i] = unique[index]
		out[i].aliases = slices.Clone(unique[index].aliases)
	}
	return out
}

func normalizeV2ModelNameInput(input v2ModelNameInput) (v2ModelNameInput, error) {
	input.publisher = strings.ToLower(strings.TrimSpace(input.publisher))
	input.wireID = strings.TrimSpace(input.wireID)
	if input.publisher == "" || len(input.publisher) > 64 || strings.ContainsAny(input.publisher, "/\\\x00") {
		return v2ModelNameInput{}, errors.New("invalid model publisher")
	}
	if input.wireID == "" || len(input.wireID) > v2ModelNameMaxLength || strings.ContainsRune(input.wireID, '\x00') {
		return v2ModelNameInput{}, errors.New("invalid upstream model ID")
	}
	canonicalID := v2CanonicalModelID(input.publisher, input.wireID)
	if canonicalID != input.wireID {
		input.aliases = append(input.aliases, input.wireID)
	}
	if input.publisher == "qwen" && canonicalID == "qwen4-max" {
		input.aliases = append(input.aliases, "qwen4-max-preview", "qwen4.0-max-preview")
	}
	input.wireID = canonicalID
	aliases := make([]string, 0, len(input.aliases))
	for _, alias := range input.aliases {
		alias = strings.TrimSpace(alias)
		if alias == "" || len(alias) > v2ModelNameMaxLength || strings.ContainsRune(alias, '\x00') || alias == input.wireID {
			continue
		}
		aliases = append(aliases, alias)
	}
	input.aliases = slices.Compact(slices.Sorted(slices.Values(aliases)))
	return input, nil
}

func v2ModelNameSourceKey(publisher, wireID string) string {
	sum := sha256.Sum256([]byte(publisher + "\x00" + wireID))
	return hex.EncodeToString(sum[:])
}

func v2ModelAliasKey(alias string) string {
	sum := sha256.Sum256([]byte(alias))
	return hex.EncodeToString(sum[:])
}

func cloneV2ModelNamesData(data v2ModelNamesData) v2ModelNamesData {
	cloned := v2ModelNamesData{Version: v2ModelNamesVersion, Names: make(map[string]string, len(data.Names)), Aliases: make(map[string]string, len(data.Aliases))}
	for key, value := range data.Names {
		cloned.Names[key] = value
	}
	for key, value := range data.Aliases {
		cloned.Aliases[key] = value
	}
	return cloned
}

func assignV2ModelNames(data *v2ModelNamesData, inputs []v2ModelNameInput, keys, baseIDs []string) ([]v2NamedModel, error) {
	if data.Version == 0 {
		*data = emptyV2ModelNamesData()
	}
	if data.Version != v2ModelNamesVersion || data.Names == nil || data.Aliases == nil {
		return nil, errors.New("invalid v2 model name store")
	}
	reserved := make(map[string]string, len(data.Names)+len(inputs))
	for sourceKey, id := range data.Names {
		if !v2ModelMapKeyValid(sourceKey) || !v2ModelIDValid(id) {
			return nil, errors.New("invalid v2 model name entry")
		}
		if previous, exists := reserved[id]; exists && previous != sourceKey {
			return nil, errors.New("duplicate v2 model ID mapping")
		}
		reserved[id] = sourceKey
	}
	type group struct {
		base string
		keys map[string]string
	}
	groups := map[string]*group{}
	for i, key := range keys {
		if existing := data.Names[key]; existing != "" {
			continue
		}
		g := groups[baseIDs[i]]
		if g == nil {
			g = &group{base: baseIDs[i], keys: map[string]string{}}
			groups[baseIDs[i]] = g
		}
		g.keys[key] = inputs[i].publisher
	}
	bases := make([]string, 0, len(groups))
	for base := range groups {
		bases = append(bases, base)
	}
	sort.Strings(bases)
	for _, base := range bases {
		g := groups[base]
		sourceKeys := make([]string, 0, len(g.keys))
		for key := range g.keys {
			sourceKeys = append(sourceKeys, key)
		}
		sort.Slice(sourceKeys, func(i, j int) bool {
			left, right := g.keys[sourceKeys[i]], g.keys[sourceKeys[j]]
			if left != right {
				if v2ModelPublisherPriority(left) != v2ModelPublisherPriority(right) {
					return v2ModelPublisherPriority(left) < v2ModelPublisherPriority(right)
				}
				return left < right
			}
			return sourceKeys[i] < sourceKeys[j]
		})
		for _, key := range sourceKeys {
			id := base
			if owner, occupied := reserved[id]; occupied && owner != key {
				id = g.keys[key] + "/" + base
				if owner, occupied = reserved[id]; occupied && owner != key {
					id = id + "~" + key[:8]
				}
			}
			if owner, occupied := reserved[id]; occupied && owner != key {
				return nil, errors.New("could not disambiguate model ID")
			}
			data.Names[key] = id
			reserved[id] = key
		}
	}
	migrateV2QwenPreviewName(data, reserved)
	if len(data.Names) > v2ModelNameMaxEntries {
		return nil, errors.New("v2 model name store is full")
	}
	out := make([]v2NamedModel, len(inputs))
	for i, input := range inputs {
		id := data.Names[keys[i]]
		if id == "" {
			return nil, errors.New("model ID assignment is missing")
		}
		aliases := slices.Clone(input.aliases)
		if id != baseIDs[i] {
			aliases = append(aliases, input.publisher+"/"+input.wireID)
		}
		aliases = slices.DeleteFunc(aliases, func(alias string) bool { return reserved[alias] != "" })
		aliases = slices.Compact(slices.Sorted(slices.Values(aliases)))
		for _, alias := range aliases {
			aliasKey := v2ModelAliasKey(alias)
			if existing, ok := data.Aliases[aliasKey]; !ok {
				data.Aliases[aliasKey] = id
			} else if existing != id {
				data.Aliases[aliasKey] = ""
			}
		}
		out[i] = v2NamedModel{id: id, aliases: aliases}
	}
	if len(data.Aliases) > v2ModelNameMaxEntries*2 {
		return nil, errors.New("v2 model alias store is full")
	}
	return out, nil
}

func migrateV2QwenPreviewName(data *v2ModelNamesData, reserved map[string]string) {
	oldKey := v2ModelNameSourceKey("qwen", "qwen4-max-preview")
	oldID := data.Names[oldKey]
	id := data.Names[v2ModelNameSourceKey("qwen", "qwen4-max")]
	if oldID == "" || id == "" {
		return
	}
	delete(data.Names, oldKey)
	delete(reserved, oldID)
	data.Aliases[v2ModelAliasKey(oldID)] = id
	for key, target := range data.Aliases {
		if target == oldID {
			data.Aliases[key] = id
		}
	}
}

func (s *v2ModelNames) resolve(name string) string {
	if s == nil || name == "" {
		return name
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		return resolveV2ModelName(s.data, name)
	}
	if !s.loaded {
		data, err := s.readPersistent()
		if err != nil {
			return name
		}
		s.data = data
		s.loaded = true
	}
	return resolveV2ModelName(s.data, name)
}

func resolveV2ModelName(data v2ModelNamesData, name string) string {
	for _, id := range data.Names {
		if id == name {
			return name
		}
	}
	if id, ok := data.Aliases[v2ModelAliasKey(name)]; ok && id != "" {
		return id
	}
	return name
}

func (s *v2ModelNames) assignPersistent(inputs []v2ModelNameInput, keys, baseIDs []string) ([]v2NamedModel, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("create v2 model name directory: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(s.dir, v2ModelNamesLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open v2 model name lock: %w", err)
	}
	defer lock.Close()
	if locked, err := lockAdmissionFile(lock, true, false); err != nil || !locked {
		return nil, errors.New("could not lock v2 model names")
	}
	data, err := s.readPersistent()
	if err != nil {
		return nil, err
	}
	before := cloneV2ModelNamesData(data)
	out, err := assignV2ModelNames(&data, inputs, keys, baseIDs)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(before.Names, data.Names) || !maps.Equal(before.Aliases, data.Aliases) {
		body, err := json.Marshal(data)
		if err != nil {
			return nil, fmt.Errorf("encode v2 model names: %w", err)
		}
		if err := fsutil.WriteFileAtomic(filepath.Join(s.dir, v2ModelNamesFile), body, 0o600); err != nil {
			return nil, fmt.Errorf("persist v2 model names: %w", err)
		}
	}
	s.data = data
	s.loaded = true
	return out, nil
}

func (s *v2ModelNames) readPersistent() (v2ModelNamesData, error) {
	path := filepath.Join(s.dir, v2ModelNamesFile)
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return emptyV2ModelNamesData(), nil
	}
	if err != nil {
		return v2ModelNamesData{}, fmt.Errorf("read v2 model names: %w", err)
	}
	var data v2ModelNamesData
	if err := json.Unmarshal(body, &data); err != nil {
		return v2ModelNamesData{}, fmt.Errorf("decode v2 model names: %w", err)
	}
	if data.Version != v2ModelNamesVersion || data.Names == nil || data.Aliases == nil || len(data.Names) > v2ModelNameMaxEntries || len(data.Aliases) > v2ModelNameMaxEntries*2 {
		return v2ModelNamesData{}, errors.New("unsupported or invalid v2 model name store")
	}
	used := map[string]string{}
	for key, id := range data.Names {
		if !v2ModelMapKeyValid(key) || !v2ModelIDValid(id) {
			return v2ModelNamesData{}, errors.New("invalid v2 model name entry")
		}
		if source, exists := used[id]; exists && source != key {
			return v2ModelNamesData{}, errors.New("duplicate v2 model ID mapping")
		}
		used[id] = key
	}
	for key, id := range data.Aliases {
		if !v2ModelMapKeyValid(key) || id != "" && !v2ModelIDValid(id) {
			return v2ModelNamesData{}, errors.New("invalid v2 model alias entry")
		}
		if id != "" {
			if _, exists := used[id]; !exists {
				return v2ModelNamesData{}, errors.New("v2 model alias target is missing")
			}
		}
	}
	return data, nil
}

func v2ModelMapKeyValid(key string) bool { return len(key) == sha256.Size*2 }

func v2ModelIDValid(id string) bool {
	return id != "" && len(id) <= v2ModelNameMaxLength && !strings.ContainsRune(id, '\x00')
}
