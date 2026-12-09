package tests

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/index"
)

const tier1 = "index tally: 3 active claim(s); `verilex index <claim>` lists a claim's words\n" +
	"item-added  A named item is in the store.\n" +
	"item-listed  A stored item shows up when a user lists the store.\n" +
	"store-opened  A new, empty store is open and ready for items.\n"

func firstLines(text string, n int) string {
	lines := strings.SplitAfter(text, "\n")
	return strings.Join(lines[:min(n, len(lines))], "")
}

// Done-when (PER-231): tier 1 is unchanged in size after adding many dormant variants. Agents pay
// for the product's active claims; words the product never uses stay dormant and out of tiers 1
// and 2, however many there are.
func TestFirstTierUnchangedByDormantVariants(t *testing.T) {
	t.Parallel()
	root := curated(t)
	equal(t, verilex(t, root, nil, "index").stdout, tier1)
	v := pinOf(t, root, "item-added")
	second := verilex(t, root, nil, "index", "item-added").stdout
	equal(t, second, v+"  A named item is in the store.\n  entry: cli  requires: store  provides: item:{name}\n  item-stored <name>\n")
	asJSON := verilex(t, root, nil, "index", "--json").stdout

	// Variants never onboarded, claims and words nobody onboarded, and words onboarded only for
	// another product.
	for i := range 30 {
		variant(t, root, fmt.Sprintf("item-v%02d", i), v, stub)
	}
	colors := []string{"amber", "beige", "coral", "denim", "ebony", "fawn", "garnet", "hazel", "indigo", "jade"}
	for _, color := range colors {
		pin := claimLike(t, root, "thing-"+color, [2]string{"sentence: A named item is in the store.", "sentence: A " + color + " thing is counted."})
		variant(t, root, "count-"+color, pin, stub)
	}
	admittedFor(t, root, "elsewhere", "item-v00", "item-v01", "count-amber")
	equal(t, strings.Count(verilex(t, root, nil, "words").stdout, "  status:   "), 3+30+10)

	equal(t, verilex(t, root, nil, "index").stdout, tier1)
	equal(t, verilex(t, root, nil, "index", "--json").stdout, asJSON)
	equal(t, verilex(t, root, nil, "index", "item-added").stdout, second)

	// A dormant claim is still found by intent, and its tier 2 lists its dormant words.
	equal(t, firstLines(verilex(t, root, nil, "index", "--intent", "a jade thing gets counted").stdout, 2), "intent: 1 claim(s) for 'a jade thing gets counted'\nthing-jade  A jade thing is counted.  (dormant)\n")
	contains(t, verilex(t, root, nil, "index", "thing-amber").stdout, "\n  count-amber <name>  (dormant)\n")
	contains(t, verilex(t, root, nil, "index", "thing-jade").stdout, "\n  count-jade <name>  (provisional)\n")
}

// Per-product active set: a vocabulary shared by two products is active for each only where it
// was used, and an alias whose words a product never used is pruned from that product's index.
func TestWordsAProductNeverUsedStayDormantForIt(t *testing.T) {
	t.Parallel()
	root := baseline(t)
	v := pinOf(t, root, "item-added")
	alias := claimLike(t, root, "item-put-done", [2]string{"    - \"`added NAME` alone", "    - \"exit 0 alone does not prove the item was stored.\"\n    - \"`added NAME` alone"})
	variant(t, root, "item-put", alias, storedRun(t, root))
	onboard(t, root, "item-put")
	both := v + "  A named item is in the store.\n  entry: cli  requires: store  provides: item:{name}\n  item-put <name>  (via item-put-done)\n  item-stored <name>\n"
	equal(t, verilex(t, root, nil, "index", "item-added").stdout, both)
	equal(t, verilex(t, root, nil, "index", "item-put-done").stdout, both)

	config := filepath.Join(root, ".verilex", "config.yaml")
	edit(t, config, "project: tally", "project: tally-mobile")
	equal(t, verilex(t, root, nil, "index").stdout, "index tally-mobile: no active claims; find one with `verilex index --intent '<what to prove>'`\n")
	equal(t, firstLines(verilex(t, root, nil, "index", "--intent", "a named item is in the store").stdout, 2), "intent: 1 claim(s) for 'a named item is in the store'\nitem-added  A named item is in the store.  (dormant)\n")

	used(t, root, "store-open | item-stored apple")
	used(t, root, "store-open | item-stored pear")
	equal(t, onboard(t, root, "item-stored").stdout, "onboarded item-stored for tally-mobile: it proves "+v+", and its correctness gate already holds\n")
	equal(t, slices.Sorted(func(yield func(string) bool) {
		for product := range decision(t, root, "item-stored").Uses {
			yield(product)
		}
	}), []string{"tally", "tally-mobile"})
	equal(t, verilex(t, root, nil, "index").stdout, "index tally-mobile: 1 active claim(s); `verilex index <claim>` lists a claim's words\nitem-added  A named item is in the store.\n")
	equal(t, verilex(t, root, nil, "index", "item-added").stdout, v+"  A named item is in the store.\n  entry: cli  requires: store  provides: item:{name}\n  item-stored <name>\n")

	edit(t, config, "project: tally-mobile", "project: tally")
	equal(t, verilex(t, root, nil, "index").stdout, tier1)
	equal(t, verilex(t, root, nil, "index", "item-added").stdout, both)
}

// Done-when (PER-231): the intent lookup returns the right claim.
func TestIntentLookupReturnsTheRightClaim(t *testing.T) {
	t.Parallel()
	root := curated(t)
	for intent, claim := range map[string]string{
		"prove a stored item shows up when the store is listed": "item-listed  A stored item shows up when a user lists the store.\n",
		"make sure an item gets added to the store":             "item-added  A named item is in the store.\n",
		"open a new empty store":                                "store-opened  A new, empty store is open and ready for items.\n",
		"item-add":                                              "item-added  A named item is in the store.\n",
	} {
		lines := strings.SplitAfter(verilex(t, root, nil, "index", "--intent", intent).stdout, "\n")
		equal(t, lines[1], claim)
	}
	equal(t, verilex(t, root, nil, "index", "--intent", "prove tenants still provision").stdout, "intent: 0 claim(s) for 'prove tenants still provision'\n")
	var found []index.Claim
	if err := json.Unmarshal([]byte(verilex(t, root, nil, "index", "--intent", "items are listed", "--json").stdout), &found); err != nil {
		t.Fatal(err)
	}
	equal(t, found[0].Claim, "item-listed")
	equal(t, found[0].Words, []index.Word{{Word: "item-listed", Args: []string{"name"}, Entry: "cli", State: index.Active}})
	done := verilex(t, root, nil, "index", "--intent", "x", "item-added")
	equal(t, done.code, 2)
	contains(t, done.stderr, "look up one thing at a time")
	for _, empty := range []string{"", "  "} {
		done = verilex(t, root, nil, "index", "--intent", empty)
		equal(t, done.code, 2)
		equal(t, done.stdout, "")
		contains(t, done.stderr, "--intent needs text that says what to prove")
	}
}

// An intent that shares one or two terms with a claim but is about something no claim describes
// finds no claim, so an agent falls back to the product verify skill instead of proving an
// unrelated claim. The two intents are real misses against verilex's own claims; real matches
// against the same claims still return, the claim that describes them first, and a claim that
// shares only one term with them never.
func TestWeakIntentMatchFindsNoClaim(t *testing.T) {
	t.Parallel()
	own, err := filepath.Abs(filepath.Join("..", ".verilex"))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "verilex")
	copyTree(t, own, filepath.Join(root, ".verilex"))
	for _, intent := range []string{
		"refused payment",
		"chain email",
	} {
		equal(t, verilex(t, root, nil, "index", "--intent", intent).stdout, "intent: 0 claim(s) for '"+intent+"'\n")
	}
	// A known miss, not a real one: "skip works" found chain-skipped until the self-check claims
	// put "skip" in several claims, so it no longer sets chain-skipped apart. Held here so a change
	// that brings it back is visible.
	equal(t, verilex(t, root, nil, "index", "--intent", "skip works").stdout, "intent: 0 claim(s) for 'skip works'\n")
	for intent, claims := range map[string][]string{
		"a chain out of order is refused":    {"chain-order-refused"},
		"a red verdict for a broken product": {"chain-red"},
		"skip a proven chain":                {"chain-skipped", "self-ledger-integrity", "self-drift"},
		"a chain runs live and cleans up":    {"chain-runs-live", "self-ledger-integrity"},
		// Once missed by every claim; the self-check claims now describe them.
		"CI scripts resolve origin/main from the branch ref only":                       {"self-ci-main-ref"},
		"CI scripts resolve origin/main from the branch ref only, refusing when absent": {"self-ci-main-ref"},
		"verify-verilex cleanup refuses sessions launched by another worker":            {"self-skill-session"},
	} {
		lines := strings.Split(strings.TrimSuffix(verilex(t, root, nil, "index", "--intent", intent).stdout, "\n"), "\n")
		equal(t, lines[0], fmt.Sprintf("intent: %d claim(s) for '%s'", len(claims), intent))
		got := []string{}
		for _, line := range lines[1:] {
			got = append(got, strings.SplitN(line, "  ", 2)[0])
		}
		equal(t, got, claims)
	}
}

// A two-term intent that shares one term with a claim finds it only when that term names the
// claim: it is what sets the claim's name apart from the other claims. `store` and `item` are in
// every claim, so `store refunds` finds nothing, and neither does a longer intent whose only
// shared terms are those (issue #49); `list works` names item-listed. Intents that share both
// terms, and longer intents the floor accepts, still return.
func TestShortIntentRejectsOneSharedTerm(t *testing.T) {
	t.Parallel()
	root := product(t)
	for _, intent := range []string{"store refunds", "store store store refund", "item refunds", "store backup",
		"store item refunds", "delete an item from the store", "store items"} {
		done := verilex(t, root, nil, "index", "--intent", intent)
		equal(t, done.code, 0)
		equal(t, done.stdout, "intent: 0 claim(s) for '"+intent+"'\n")
	}
	for intent, claims := range map[string][]string{
		"tally list":                {"item-listed", "item-added"},
		"store opens":               {"store-opened"},
		"item added":                {"item-added"},
		"item added refund payment": {"item-added"},
		"after tally add apple, tally list shows apple": {"item-listed"},
		"list works":      {"item-listed"},
		"add apple":       {"item-added"},
		"open command":    {"store-opened"},
		"the add command": {"item-added"},
		"tally exits":     {"item-added", "store-opened"},
	} {
		done := verilex(t, root, nil, "index", "--intent", intent)
		equal(t, done.code, 0)
		lines := strings.Split(strings.TrimSuffix(done.stdout, "\n"), "\n")
		equal(t, lines[0], fmt.Sprintf("intent: %d claim(s) for '%s'", len(claims), intent))
		found := []string{}
		for _, line := range lines[1:] {
			found = append(found, strings.SplitN(line, "  ", 2)[0])
		}
		equal(t, found, claims)
	}
}

// A weak intent finds no claim whatever shape the product has (issue #49): in a product with one
// claim, where every term sets the claim apart, and in one where a claim lacks the shared nouns, so
// they no longer sit in every claim. Its subject (refunds, deleting) is a term no claim found
// holds, and the intent names none of them. Intents that name their claim still find it.
func TestWeakIntentFindsNoClaimInAnyProduct(t *testing.T) {
	t.Parallel()
	one := product(t)
	for _, path := range []string{claimFile(one, "item-added"), claimFile(one, "item-listed"),
		filepath.Join(one, ".verilex", "words", "item-stored"), filepath.Join(one, ".verilex", "words", "item-listed")} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	four := product(t)
	report := strings.NewReplacer("claim: store-opened", "claim: report-printed", "sentence: A new, empty store is open and ready for items.", "sentence: A printed report shows the totals.",
		"provides: [store]", "provides: []", "action: \"`tally open` exits 0 and prints `opened`.\"", "action: \"`tally report` exits 0.\"",
		"observation: store.json holds no items.", "observation: the report lists totals.").Replace(read(t, claimFile(four, "store-opened")))
	write(t, claimFile(four, "report-printed"), report, 0644)
	for _, c := range []struct {
		root   string
		intent string
		claims []string
	}{
		{one, "store item refunds", nil},
		{one, "store items refunds", nil},
		{one, "delete an item from the store", nil},
		{one, "make sure an item gets added to the store", nil},
		{one, "prove the store opens", []string{"store-opened"}},
		{one, "open a new empty store", []string{"store-opened"}},
		{four, "store item refunds", nil},
		{four, "store items refunds", nil},
		{four, "delete an item from the store", nil},
		{four, "a user lists the store", []string{"item-listed"}},
		{four, "item added refund payment", []string{"item-added"}},
		{four, "make sure an item gets added to the store", []string{"item-added"}},
	} {
		done := verilex(t, c.root, nil, "index", "--intent", c.intent)
		equal(t, done.code, 0)
		lines := strings.Split(strings.TrimSuffix(done.stdout, "\n"), "\n")
		equal(t, lines[0], fmt.Sprintf("intent: %d claim(s) for '%s'", len(c.claims), c.intent))
		for i, claim := range c.claims {
			equal(t, strings.SplitN(lines[i+1], "  ", 2)[0], claim)
		}
	}
}

// A weak intent finds no claim in a larger product where the shared nouns sit in only half of the
// claims, so each is rare (zero-trust re-check of #62, D5). A rare name term names a claim only when
// no other claim found holds it; intents that name their claim still find it.
func TestWeakIntentFindsNoClaimInALargerProduct(t *testing.T) {
	t.Parallel()
	root := product(t)
	feature := "# Reports\n\n## Sub-features\n\n- `report-print` prints the totals.\n- `backup-write` writes a backup copy.\n- `user-sign-in` signs a user in.\n\n" +
		"## Driving it with the tally CLI\n\n- `report-print`: Run `bin/tally report`. Expect exit 0 and a totals line.\n" +
		"- `backup-write`: Run `bin/tally backup`. Expect exit 0 and a backup file.\n- `user-sign-in`: Run `bin/tally login`. Expect exit 0 and a session file.\n"
	write(t, filepath.Join(root, ".cursor", "skills", "verify-tally", "features", "reports.md"), feature, 0644)
	for _, c := range [][4]string{
		{"report-printed", "report-print", "A printed report shows the totals.", "Expect exit 0 and a totals line."},
		{"backup-written", "backup-write", "A backup copy of the data file is written.", "Expect exit 0 and a backup file."},
		{"user-signed-in", "user-sign-in", "A user can sign in with a password.", "Expect exit 0 and a session file."},
	} {
		write(t, claimFile(root, c[0]), "claim: "+c[0]+"\nsentence: "+c[2]+"\nentry: [cli]\nevidence:\n  action: run it\n  observation: it works\nsources:\n  - ref: verify-tally/features/reports.md#"+c[1]+"\n    prose: 000000000000\n    requirements:\n      - \""+c[3]+"\"\n", 0644)
	}
	for _, c := range []struct {
		intent string
		claims []string
	}{
		{"store item refunds", nil},
		{"store items refunds", nil},
		{"delete an item from the store", nil},
		{"prove the store opens", []string{"store-opened"}},
		{"a user lists the store", []string{"item-listed"}},
		{"make sure an item gets added to the store", []string{"item-added"}},
		{"print the report", []string{"report-printed"}},
	} {
		done := verilex(t, root, nil, "index", "--intent", c.intent)
		equal(t, done.code, 0)
		lines := strings.Split(strings.TrimSuffix(done.stdout, "\n"), "\n")
		equal(t, lines[0], fmt.Sprintf("intent: %d claim(s) for '%s'", len(c.claims), c.intent))
		for i, claim := range c.claims {
			equal(t, strings.SplitN(lines[i+1], "  ", 2)[0], claim)
		}
	}
}

// A claim grouped under another as its alias is found by its own name and sentence as strongly
// as the claim it is grouped under, so an agent that types the alias it saw finds the claim.
func TestIntentFindsAClaimByItsAlias(t *testing.T) {
	t.Parallel()
	root := baseline(t)
	v := pinOf(t, root, "item-added")
	alias := claimLike(t, root, "entry-persisted", [2]string{"    - \"`added NAME` alone", "    - \"exit 0 alone does not prove the item was stored.\"\n    - \"`added NAME` alone"})
	variant(t, root, "item-put", alias, storedRun(t, root))
	equal(t, strings.SplitN(onboard(t, root, "item-put").stdout, "\n", 2)[0], "onboarded item-put: variant of "+v+" through claim entry-persisted, matched mechanically; caught dropped-add")
	for _, intent := range []string{"entry-persisted", "an entry is persisted", "entry-persisted still works"} {
		lines := strings.SplitAfter(verilex(t, root, nil, "index", "--intent", intent).stdout, "\n")
		equal(t, lines[0], "intent: 1 claim(s) for '"+intent+"'\n")
		equal(t, strings.SplitN(lines[1], "  ", 2)[0], "item-added")
	}
}

// changed runs the change lookup and checks every chain it reports against `verilex plan`.
func changed(t *testing.T, root string, files ...string) index.Change {
	t.Helper()
	args := []string{"index", "--json"}
	for _, file := range files {
		args = append(args, "--changed", file)
	}
	var change index.Change
	if err := json.Unmarshal([]byte(verilex(t, root, nil, args...).stdout), &change); err != nil {
		t.Fatal(err)
	}
	for _, c := range change.Chains {
		done := plan(t, root, c.Chain)
		first := strings.SplitN(done.stdout, "\n", 2)[0]
		switch {
		case c.Refused:
			equal(t, done.code, 2)
			equal(t, done.stderr, "verilex: refused: "+c.Reason+"\n")
		case c.Run:
			equal(t, done.code, 0)
			equal(t, strings.HasPrefix(first, "plan: skip 0, run "), true)
			var p struct{ Rerun string }
			if err := json.Unmarshal([]byte(plan(t, root, c.Chain, "--json").stdout), &p); err != nil {
				t.Fatal(err)
			}
			equal(t, p.Rerun, c.Reason)
		default:
			equal(t, done.code, 0)
			equal(t, first, fmt.Sprintf("plan: skip %d, run 0", strings.Count(c.Chain, "|")+1))
			contains(t, done.stdout, "relies on run "+c.ReliesOn+"\n")
		}
	}
	return change
}

func claimsOf(change index.Change) []string {
	names := []string{}
	for _, c := range change.Claims {
		names = append(names, c.Claim)
	}
	return names
}

// Done-when (PER-231): the change lookup returns the claims whose dependencies cover the touched
// files, and agrees with `plan` on what must re-run.
func TestChangeLookupAgreesWithPlan(t *testing.T) {
	t.Parallel()
	root := curated(t)
	first := green(t, root, nil, chain)
	equal(t, green(t, root, nil, "store-open | item-stored apple").Skipped, true)

	change := changed(t, root, "README.md")
	equal(t, claimsOf(change), []string{})
	equal(t, len(change.Chains), 0)
	equal(t, verilex(t, root, nil, "index", "--changed", "README.md").stdout, "changed: 0 claim(s); 0 of 0 known chain(s) must re-run\n")

	// Every word reads bin/tally. Touched but unchanged, it re-runs nothing plan would skip.
	change = changed(t, root, "bin/tally")
	equal(t, claimsOf(change), []string{"item-added", "item-listed", "store-opened"})
	equal(t, change.Chains, []index.Rerun{
		{Chain: "store-open | item-stored apple", ReliesOn: first.Run},
		{Chain: chain, ReliesOn: first.Run},
	})

	appendTo(t, filepath.Join(root, ".verilex", "words", "item-listed", "run"), "\n")
	change = changed(t, root, ".verilex/words/item-listed/run")
	equal(t, claimsOf(change), []string{"item-listed"})
	equal(t, change.Chains, []index.Rerun{{Chain: chain, Run: true, Reason: "item-listed apple: word changed"}})
	equal(t, verilex(t, root, nil, "index", "--changed", ".verilex/words/item-listed/run").stdout, "changed: 1 claim(s); 1 of 1 known chain(s) must re-run\nitem-listed  A stored item shows up when a user lists the store.\n  run  "+chain+": item-listed apple: word changed\n")

	// A changed requirement in the verify skill holds the claim's words; a new claim version
	// refuses their chains, in the lookup as in plan.
	changeAddRequirement(t, root)
	change = changed(t, root, ".cursor/skills/verify-tally/features/items.md")
	equal(t, claimsOf(change), []string{"item-added", "item-listed"})
	equal(t, change.Chains[0], index.Rerun{Chain: "store-open | item-stored apple", Run: true, Reason: "item-stored apple: drift-suspect: " + reviewAdd})
	edit(t, claimFile(root, "item-added"), "observation: store.json lists NAME.", "observation: store.json lists NAME once.")
	change = changed(t, root, ".verilex/claims/item-added.yaml")
	equal(t, claimsOf(change), []string{"item-added"})
	for _, c := range change.Chains {
		equal(t, c.Refused, true)
	}
}

// copyTree copies a product into dir, writing its files in reverse order at another time.
// The change lookup follows a word grouped under another claim to that claim's file: an edit to
// the grouped claim makes plan re-run the alias word's chains, through a planted defect or a new
// version, so the lookup lists them too.
func TestChangeLookupFollowsAliasWordsToTheirGroupedClaim(t *testing.T) {
	t.Parallel()
	root := baseline(t)
	alias := claimLike(t, root, "item-put-done", [2]string{"    - \"`added NAME` alone", "    - \"exit 0 alone does not prove the item was stored.\"\n    - \"`added NAME` alone"})
	variant(t, root, "item-put", alias, storedRun(t, root))
	onboard(t, root, "item-put")
	used(t, root, "store-open | item-put pear")
	equal(t, strings.SplitN(plan(t, root, "store-open | item-put pear").stdout, "\n", 2)[0], "plan: skip 2, run 0")
	original := read(t, claimFile(root, "item-added"))
	reruns := func() []string {
		names := []string{}
		for _, c := range changed(t, root, claimFile(root, "item-added")).Chains {
			if c.Run {
				names = append(names, c.Chain)
			}
		}
		return names
	}
	edit(t, claimFile(root, "item-added"), "  dropped-add: {TALLY_DEFECT: drop-adds}\n", "  dropped-add: {TALLY_DEFECT: drop-adds}\n  lost-add: {TALLY_DEFECT: drop-adds}\n")
	contains(t, strings.Join(reruns(), "\n"), "store-open | item-put pear")
	write(t, claimFile(root, "item-added"), original, 0644)
	edit(t, claimFile(root, "item-added"), "sentence: A named item is in the store.", "sentence: A named item is kept in the store.")
	contains(t, strings.Join(reruns(), "\n"), "store-open | item-put pear")
}

// A word re-pinned to another claim after onboarding is not onboarded for that claim, so the index
// lists it there as provisional and the claim does not become active.
func TestRepinnedWordIsNotActiveUnderItsNewClaim(t *testing.T) {
	t.Parallel()
	root := baseline(t)
	noted := claimLike(t, root, "item-noted", [2]string{"sentence: A named item is in the store.", "sentence: A named item is noted in the store."})
	tier1 := verilex(t, root, nil, "index").stdout
	edit(t, filepath.Join(root, ".verilex", "words", "item-stored", "word.md"), "claim: "+pinOf(t, root, "item-added"), "claim: "+noted)
	equal(t, verilex(t, root, nil, "index").stdout, strings.NewReplacer("3 active", "2 active", "item-added  A named item is in the store.\n", "").Replace(tier1))
	equal(t, verilex(t, root, nil, "index", "item-noted").stdout, noted+"  A named item is noted in the store.\n  entry: cli  requires: store  provides: item:{name}\n  item-stored <name>  (provisional, drift-suspect)\n")
}

// Once a claim moves to a new version, no word was onboarded for it yet: tier 1 drops it, and its
// stale word, like an alias word grouped under its old version, is provisional.
func TestClaimWithANewVersionIsNotActive(t *testing.T) {
	t.Parallel()
	root := baseline(t)
	alias := claimLike(t, root, "item-put-done", [2]string{"    - \"`added NAME` alone", "    - \"exit 0 alone does not prove the item was stored.\"\n    - \"`added NAME` alone"})
	variant(t, root, "item-put", alias, storedRun(t, root))
	onboard(t, root, "item-put")
	tier1 := verilex(t, root, nil, "index").stdout
	edit(t, claimFile(root, "item-added"), "sentence: A named item is in the store.", "sentence: A named item is removed from the store.")
	removed := pinOf(t, root, "item-added")
	equal(t, verilex(t, root, nil, "index").stdout, strings.NewReplacer("3 active", "2 active", "item-added  A named item is in the store.\n", "").Replace(tier1))
	equal(t, verilex(t, root, nil, "index", "item-added").stdout, removed+"  A named item is removed from the store.\n  entry: cli  requires: store  provides: item:{name}\n  item-stored <name>  (provisional, drift-suspect)\n")
	contains(t, verilex(t, root, nil, "index", "item-put-done").stdout, "\n  item-put <name>  (provisional, drift-suspect)\n")
}

func copyTree(t *testing.T, from, dir string) {
	t.Helper()
	paths := []string{}
	err := filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err == nil {
			paths = append(paths, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(paths)
	for _, path := range paths {
		rel, _ := filepath.Rel(from, path)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(dir, rel)
		if info.IsDir() {
			if err = os.MkdirAll(dest, info.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err = os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			t.Fatal(err)
		}
		write(t, dest, read(t, path), info.Mode().Perm())
	}
}

// Done-when (PER-231): regenerating the index from the records is deterministic. The index is
// generated on every call from the claim files, the word contracts and the grouping file; the
// same records give the same bytes, whatever the run history, file order or file times.
func TestIndexRegenerationIsDeterministic(t *testing.T) {
	t.Parallel()
	root := baseline(t)
	for _, color := range []string{"amber", "beige", "coral"} {
		pin := claimLike(t, root, "thing-"+color, [2]string{"sentence: A named item is in the store.", "sentence: A " + color + " thing is counted."})
		variant(t, root, "count-"+color, pin, stub)
	}
	lookups := [][]string{
		{"index"}, {"index", "--json"}, {"index", "item-added"}, {"index", "item-added", "--json"},
		{"index", "item-added", "item-stored"}, {"index", "item-added", "item-stored", "--json"},
		{"index", "--intent", "a thing is counted"}, {"index", "--intent", "an item is added", "--json"},
	}
	generate := func(root string) []string {
		result := []string{}
		for _, args := range lookups {
			done := verilex(t, root, nil, args...)
			equal(t, done.code, 0)
			result = append(result, done.stdout)
		}
		return result
	}
	before := generate(root)
	equal(t, before[4], "item-stored <name>  proves "+pinOf(t, root, "item-added")+" through cli; admitted\n  requires: store  provides: item:{name}\n  inputs: bin/tally  env: TALLY_DEFECT, TALLY_SIMULATE_LOCK  timeout: 1800s\n  proven on: store-open | item-stored apple\n")
	equal(t, generate(root), before)
	used(t, root, "store-open | item-stored fig")
	equal(t, generate(root), before)

	elsewhere := filepath.Join(t.TempDir(), "tally")
	copyTree(t, root, elsewhere)
	equal(t, generate(elsewhere), before)
}

// Tier 2 marks a word drift-suspect when its files changed since onboarding, as tier 3 does.
func TestSecondTierMarksDriftSuspectWords(t *testing.T) {
	t.Parallel()
	root := baseline(t)
	before := verilex(t, root, nil, "index", "item-listed").stdout
	appendTo(t, filepath.Join(root, ".verilex", "words", "item-listed", "run"), "\n")
	after := verilex(t, root, nil, "index", "item-listed").stdout
	equal(t, after, strings.Replace(before, "  item-listed <name>\n", "  item-listed <name>  (drift-suspect)\n", 1))
	contains(t, verilex(t, root, nil, "index", "item-listed", "item-listed").stdout, "drift-suspect")
	contains(t, verilex(t, root, nil, "index", "--json", "item-listed").stdout, `"drift_suspect": true`)
}
