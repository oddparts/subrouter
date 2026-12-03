package proxy

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Discovery shows one row per model family, newest version only; hidden ids still work when named directly.
var (
	ccDatedSuffix   = regexp.MustCompile(`-(\d{4}|\d{8})$`)
	ccVariantSuffix = regexp.MustCompile(`-(highspeed|\d+k)$`)
	ccVersionPart   = regexp.MustCompile(`\d+(\.\d+)*`)
	ccClaudeID      = regexp.MustCompile(`^claude-([a-z]+)-(\d+(?:-\d+)?)(-\d{8})?$`)
)

// ccFamily splits a model id into its family, its version and whether it is a dated snapshot. A variant (a faster
// or longer-context build of the same model) reports ok=false and is not offered.
func ccFamily(id string) (family string, version []int, dated, ok bool) {
	if m := ccClaudeID.FindStringSubmatch(id); m != nil {
		return "claude-" + m[1], ccVersionNumbers(strings.ReplaceAll(m[2], "-", ".")), m[3] != "", true
	}
	base := id
	if ccVariantSuffix.MatchString(base) {
		return "", nil, false, false
	}
	if loc := ccDatedSuffix.FindStringIndex(base); loc != nil {
		base, dated = base[:loc[0]], true
	}
	loc := ccVersionPart.FindStringIndex(base)
	if loc == nil {
		return base, nil, dated, true
	}
	return base[:loc[0]] + "*" + base[loc[1]:], ccVersionNumbers(base[loc[0]:loc[1]]), dated, true
}

func ccVersionNumbers(s string) []int {
	var out []int
	for _, part := range strings.Split(s, ".") {
		n, _ := strconv.Atoi(part)
		out = append(out, n)
	}
	return out
}

// ccNewer reports whether version a beats b, an undated build beating a dated one of the same version.
func ccNewer(a, b []int, aDated, bDated bool) bool {
	for i := 0; i < max(len(a), len(b)); i++ {
		x, y := 0, 0
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return x > y
		}
	}
	return bDated && !aDated
}

type ccPick struct {
	index   int
	id      string
	version []int
	dated   bool
}

// ccCurate keeps the newest model of each family among rows whose id idOf extracts. Rows keep their order.
func ccCurate(rows []json.RawMessage, idOf func(string) string) []json.RawMessage {
	best := map[string]ccPick{}
	for i, row := range rows {
		id := idOf(modelRowID(row))
		family, version, dated, ok := ccFamily(id)
		if !ok {
			continue
		}
		if cur, seen := best[family]; !seen || ccNewer(version, cur.version, dated, cur.dated) {
			best[family] = ccPick{index: i, id: id, version: version, dated: dated}
		}
	}
	keep := map[int]bool{}
	for _, pick := range best {
		keep[pick.index] = true
	}
	var out []json.RawMessage
	for i, row := range rows {
		if keep[i] {
			out = append(out, row)
		}
	}
	return out
}

// ccCurateRoutes offers each non-Claude model once: the newest of its family, on the first route that serves it.
// It also returns every alias of each model id in route order, so a request can move to another route.
func ccCurateRoutes(rows []json.RawMessage) ([]json.RawMessage, map[string][]string) {
	routesOf := map[string][]string{}
	var unique []json.RawMessage
	for _, row := range rows {
		alias := modelRowID(row)
		_, id, _ := parseClaudeCodeModel(alias)
		if len(routesOf[id]) == 0 {
			unique = append(unique, row)
		}
		routesOf[id] = append(routesOf[id], alias)
	}
	return ccCurate(unique, func(alias string) string {
		_, id, _ := parseClaudeCodeModel(alias)
		return id
	}), routesOf
}

func modelRowID(row json.RawMessage) string {
	var m struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(row, &m)
	return m.ID
}
