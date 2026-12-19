package main

import (
	"fmt"
	"slices"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/proxy"
)

func commandProvider(name string) accounts.Provider {
	switch name {
	case "codex", "openai", "chatgpt":
		return accounts.ProviderCodex
	case "claude", "anthropic":
		return accounts.ProviderClaude
	case "agy", "antigravity":
		return accounts.ProviderAntigravity
	case "kimi", "moonshot":
		return accounts.ProviderKimi
	case "grok", "xai":
		return accounts.ProviderGrok
	case "qwen":
		return accounts.ProviderQwen
	}
	if p, ok := proxy.APIKeyProviderForName(name); ok {
		return proxy.APIKeyAccountProvider(p)
	}
	return ""
}

func providerHelp(p accounts.Provider) string {
	name := string(p)
	var modes string
	switch p {
	case accounts.ProviderCodex:
		modes = `  sr codex add [--oauth | --device-auth]
  sr codex login [--device-auth]
  sr codex sync --server NAME [--dry-run] [--all] [--email ADDRESS] [--yes] [--device-auth]
`
	case accounts.ProviderClaude:
		modes = srClaudeHelp
	case accounts.ProviderAntigravity:
		name = "agy"
		modes = antigravityManagementHelp
	case accounts.ProviderKimi:
		modes = `  sr kimi add LABEL [--oauth]
  sr kimi login LABEL
`
	case accounts.ProviderGrok:
		modes = `  sr grok add [--oauth]
  sr grok login (local only)
`
	case accounts.ProviderQwen:
		modes = `  sr qwen add LABEL [--oauth]
  sr qwen login LABEL --oauth
  sr qwen subscription login LABEL
  sr qwen subscription list
  sr qwen subscription remove LABEL
  sr qwen add-key [LABEL] --backend token-plan|coding-plan
  sr qwen quota login ACCOUNT [--console-account LABEL] [--access-key-file PATH]
  sr qwen label ACCOUNT LABEL
  The older sr qwen login ACCOUNT authorizes console quota access.
`
	}
	if p != accounts.ProviderAntigravity && p != accounts.ProviderQwen {
		modes += fmt.Sprintf("  sr %s add-key [LABEL]\n", name)
	}
	if p != accounts.ProviderAntigravity && p != accounts.ProviderClaude {
		modes += fmt.Sprintf("  sr %[1]s list [--ids]\n  sr %[1]s remove ACCOUNT\n", name)
	}
	if p != accounts.ProviderAntigravity {
		modes += fmt.Sprintf("  sr %s remove ACCOUNT --api-key   Remove a local key\n", name)
	}
	if p == accounts.ProviderCodex || p == accounts.ProviderClaude {
		modes += fmt.Sprintf("  sr %s remove ID --server NAME    Remove a server account\n", name)
	}
	return modes + fmt.Sprintf("  sr %s status [--json] [--refresh]\nUse --server NAME for one command.\n", name)
}

// Leave option values intact when removing the one-command server override.
func splitServerOption(args []string) ([]string, string, error) {
	var target string
	var out []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "--":
			return append(out, args[i:]...), target, nil
		case "--token", "--credential-file", "--backend", "--provider", "--console-account", "--access-key-file", "--email",
			"-backend", "-provider", "-console-account", "-access-key-file", "-email":
			out = append(out, arg)
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		value, ok := strings.CutPrefix(arg, "--server=")
		if arg == "--server" {
			ok = true
			if i+1 < len(args) {
				i++
				value = args[i]
			} else {
				value = ""
			}
		}
		if !ok {
			out = append(out, arg)
			continue
		}
		if target != "" || strings.TrimSpace(value) == "" || strings.HasPrefix(value, "-") {
			return nil, "", fmt.Errorf("supply one server name with --server")
		}
		target = strings.TrimSpace(value)
	}
	return out, target, nil
}

func (r *srRunner) providerArgs(args []string) ([]string, error) {
	if len(args) == 0 {
		return args, nil
	}
	p := commandProvider(args[0])
	if p == "" && !slices.Contains([]string{"status", "list", "ls", "add-key", "add-api-key", "remove", "rm", "add"}, args[0]) {
		return args, nil
	}
	var err error
	args, r.target, err = splitServerOption(args)
	if err != nil {
		return nil, err
	}
	if args[0] == "add" && len(args) > 1 {
		name := strings.ToLower(args[1])
		p = commandProvider(name)
		if p != "" {
			args = append([]string{name, "add"}, args[2:]...)
		}
	}
	if p == "" {
		if len(args) == 1 && args[0] == "add" {
			provider, err := r.promptProvider()
			if err != nil {
				return nil, err
			}
			return providerEnrollmentArgs(commandProvider(provider), "login", nil)
		}
		return args, nil
	}
	name := string(p)
	if len(args) == 1 || slices.Contains([]string{"help", "--help", "-h"}, args[1]) || len(args) == 3 && (args[2] == "--help" || args[2] == "-h") {
		fmt.Fprint(r.out, providerHelp(p))
		return nil, nil
	}
	verb, rest := args[1], args[2:]
	if p == accounts.ProviderQwen {
		switch verb {
		case "label":
			return args, nil
		case "quota":
			if len(rest) == 0 || rest[0] != "login" {
				return nil, fmt.Errorf("usage: sr qwen quota login ACCOUNT")
			}
			return append([]string{"qwen", "login"}, rest[1:]...), nil
		case "subscription":
			if len(rest) == 0 {
				return args, nil
			}
			switch rest[0] {
			case "login", "add":
				verb, rest = "add", rest[1:]
			case "status":
				verb, rest, p = "status", rest[1:], accounts.ProviderQwenOAuth
			default:
				return args, nil
			}
		case "login":
			if !slices.Contains(rest, "--oauth") {
				return append([]string{"qwen", "login"}, rest...), nil
			}
		}
	}
	if verb == "rm" {
		verb = "remove"
	}
	if verb == "ls" {
		verb = "list"
	}
	switch verb {
	case "sync", "diff":
		if p != accounts.ProviderCodex || isLocalServerName(r.target) {
			return nil, fmt.Errorf("usage: sr codex sync --server NAME [--dry-run]")
		}
		return append([]string{"server", verb, r.target}, rest...), nil
	case "add-key":
		if p == accounts.ProviderAntigravity {
			return nil, fmt.Errorf("use sr agy add LABEL --credential-file PATH")
		}
		for _, a := range rest {
			if key, _, _ := strings.Cut(a, "="); key == "--provider" || key == "-provider" {
				return nil, fmt.Errorf("provider already specified")
			}
		}
		return append([]string{"add-key", "--provider", name}, rest...), nil
	case "status":
		r.provider = p
		return append([]string{"status"}, rest...), nil
	case "list", "remove":
		if verb == "remove" && p != accounts.ProviderAntigravity {
			if i := slices.Index(rest, "--api-key"); i >= 0 {
				r.keyOnly = true
				rest = slices.Delete(slices.Clone(rest), i, i+1)
			}
		}
		if verb == "remove" && (len(rest) != 1 || strings.TrimSpace(rest[0]) == "" || strings.HasPrefix(rest[0], "-")) {
			return nil, fmt.Errorf("usage: sr %s remove ACCOUNT", name)
		}
		if p == accounts.ProviderAntigravity || p == accounts.ProviderKimi && verb == "remove" && !r.keyOnly {
			if verb == "list" && len(rest) > 0 {
				return nil, fmt.Errorf("usage: sr %s list", name)
			}
			return append([]string{name, verb}, rest...), nil
		}
		if p == accounts.ProviderClaude && verb == "remove" && r.target == "" && !r.keyOnly {
			return []string{"claude", "remove", rest[0]}, nil
		}
		r.provider = p
		return append([]string{verb}, rest...), nil
	case "add", "login", "import":
		return providerEnrollmentArgs(p, verb, rest)
	}
	if r.target != "" {
		return nil, fmt.Errorf("--server is unsupported for this command")
	}
	return args, nil
}

func providerEnrollmentArgs(p accounts.Provider, verb string, rest []string) ([]string, error) {
	name := string(p)

	if p == accounts.ProviderAntigravity {
		if verb == "login" || slices.Contains(rest, "--oauth") {
			return nil, fmt.Errorf("use sr agy add LABEL --credential-file PATH")
		}
		if len(rest) == 3 && rest[0] == "--credential-file" {
			rest = []string{rest[2], rest[0], rest[1]}
		}
		return append([]string{name, verb}, rest...), nil
	}
	if verb == "import" {
		return nil, fmt.Errorf("unsupported import for %s", name)
	}
	if p == accounts.ProviderClaude {
		if verb == "login" {
			rest = append([]string{"--oauth"}, rest...)
		}
		if _, err := parseClaudeAddArgs(rest); err != nil {
			return nil, err
		}
		return append([]string{"add", "claude"}, rest...), nil
	}
	if p == accounts.ProviderCodex {
		if _, err := parseRemoteAddArgs("add codex", rest); err != nil {
			return nil, fmt.Errorf("usage: sr codex add [--oauth | --device-auth]: %w", err)
		}
		return append([]string{"add", "codex"}, rest...), nil
	}
	if i := slices.Index(rest, "--oauth"); i >= 0 {
		rest = slices.Delete(slices.Clone(rest), i, i+1)
	}
	switch p {
	case accounts.ProviderGrok:
		if len(rest) != 0 {
			return nil, fmt.Errorf("usage: sr grok add [--oauth]")
		}
		return []string{"add", "grok"}, nil
	case accounts.ProviderKimi, accounts.ProviderQwen:
		if len(rest) > 1 || len(rest) == 1 && strings.HasPrefix(rest[0], "-") || len(rest) == 0 && p == accounts.ProviderQwen {
			return nil, fmt.Errorf("usage: sr %s add LABEL [--oauth]", name)
		}
		if p == accounts.ProviderQwen {
			return append([]string{"qwen", "subscription", "login"}, rest...), nil
		}
		return append([]string{"kimi", "login"}, rest...), nil
	default:
		return nil, fmt.Errorf("use sr %s add-key [LABEL]", name)
	}
}

func (r srRunner) matchesProvider(p accounts.Provider) bool {
	if p == "" {
		p = accounts.ProviderCodex
	}
	return r.provider == "" || p == r.provider || p.Family() == r.provider
}

func (r srRunner) providerRows(rows []srUsageRow) []srUsageRow {
	if r.provider == "" {
		return rows
	}
	return slices.DeleteFunc(rows, func(row srUsageRow) bool { return !r.matchesProvider(usageProvider(row)) })
}
