package voice

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"
)

// The house's API test cannot see a module's routes (they are served
// through one mount), so the module holds its own rows in docs/api.md to
// its routes: a route renamed here without the docs fails here, not in
// the hands of someone scripting against the documented path.
func TestEveryRouteIsInTheAPIDocsAndNothingElse(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "api.md"))
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	row := regexp.MustCompile("(?m)^\\| (GET|POST|PUT|PATCH|DELETE) \\| `/modules/voice([^`]*)` \\|")
	for _, m := range row.FindAllStringSubmatch(string(doc), -1) {
		documented[m[1]+" "+m[2]] = true
	}
	live := map[string]bool{}
	for r := range (&Module{}).Routes() {
		live[r] = true
	}
	var missing, stale []string
	for r := range live {
		if !documented[r] {
			missing = append(missing, r)
		}
	}
	for r := range documented {
		if !live[r] {
			stale = append(stale, r)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing)+len(stale) > 0 {
		t.Errorf("docs/api.md is out of step with the voice routes\nnot documented: %v\ndocumented but gone: %v", missing, stale)
	}
}
