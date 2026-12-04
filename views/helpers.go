package views

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/a-h/templ"
	"github.com/mark3labs/anyabi.xyz/components/combobox"
)

// surface is the look of the cards that float above the page backdrop:
// slightly translucent, blurred behind, lifted by a shadow, and roomier on
// larger screens.
const surface = "bg-card/80 shadow-lg shadow-black/5 backdrop-blur-md sm:[--card-spacing:--spacing(6)] dark:shadow-black/40"

// Chain is a network the user can pick in the explorer.
type Chain struct {
	ID   string
	Name string
}

// Chains turns the generated name -> chain id map into a list sorted by name,
// with one entry per chain id (the map has a few aliases for the same chain).
func Chains(chainIDs map[string]int64) []Chain {
	chains := make([]Chain, 0, len(chainIDs))
	for name, id := range chainIDs {
		chains = append(chains, Chain{ID: fmt.Sprint(id), Name: name})
	}
	sort.Slice(chains, func(i, j int) bool {
		a, b := strings.ToLower(chains[i].Name), strings.ToLower(chains[j].Name)
		if a != b {
			return a < b
		}
		return chains[i].Name < chains[j].Name
	})

	seen := make(map[string]bool, len(chains))
	unique := chains[:0]
	for _, c := range chains {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		unique = append(unique, c)
	}
	return unique
}

// chainItems are the value -> label pairs the combobox needs to show the
// selected network's name in its input.
func chainItems(chains []Chain) []combobox.ItemData {
	items := make([]combobox.ItemData, len(chains))
	for i, c := range chains {
		items[i] = combobox.ItemData{Value: c.ID, Label: c.Name}
	}
	return items
}

// ResultProps describes a successfully resolved ABI.
type ResultProps struct {
	Name    string
	Address string
	Chain   string
	ABI     []map[string]interface{}
}

// abiJSON pretty-prints the ABI for display and for the copy button.
func abiJSON(abi []map[string]interface{}) string {
	b, err := json.MarshalIndent(abi, "", "    ")
	if err != nil {
		return "[]"
	}
	return string(b)
}

// abiCounts summarises the ABI by entry type ("4 functions", "1 event"),
// skipping the kinds it doesn't have.
func abiCounts(abi []map[string]interface{}) []string {
	kinds := []struct{ kind, singular, plural string }{
		{"function", "function", "functions"},
		{"event", "event", "events"},
		{"error", "error", "errors"},
	}
	totals := make(map[string]int, len(kinds))
	for _, entry := range abi {
		if kind, ok := entry["type"].(string); ok {
			totals[kind]++
		}
	}

	counts := make([]string, 0, len(kinds))
	for _, k := range kinds {
		n := totals[k.kind]
		if n == 0 {
			continue
		}
		noun := k.plural
		if n == 1 {
			noun = k.singular
		}
		counts = append(counts, fmt.Sprintf("%d %s", n, noun))
	}
	return counts
}

// withAttrs adds extra attributes to a set of component attributes, such as
// the ones a tooltip trigger needs.
func withAttrs(base templ.Attributes, extra templ.Attributes) templ.Attributes {
	for k, v := range extra {
		base[k] = v
	}
	return base
}
