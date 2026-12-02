package mav

import (
	"path/filepath"
	"strings"
	"testing"
)

func insideTestTree() []Element {
	return []Element{
		{ID: "SearchBar.input", Role: "textField", Depth: 0},
		{Label: "iphone 15", Role: "text", Depth: 1},
		{Label: "ipad", Role: "text", Depth: 2},
		{ID: "Results", Role: "list", Depth: 0},
		{Label: "iphone 14", Role: "text", Depth: 1},
		{ID: "Footer", Role: "group", Depth: 0},
		{Label: "iphone footer", Role: "text", Depth: 1},
	}
}

func matchLabels(t *testing.T, elements []Element, selector Selector) []string {
	t.Helper()
	got, err := MatchElements(elements, selector)
	if err != nil {
		t.Fatalf("MatchElements: %v", err)
	}
	labels := []string{}
	for _, el := range got {
		labels = append(labels, el.Label)
	}
	return labels
}

func TestMatchElementsInsideSelectsDescendantsOfAnyDepth(t *testing.T) {
	got := matchLabels(t, insideTestTree(), Selector{
		Role:   "text",
		Inside: &Selector{ID: "SearchBar.input"},
	})
	// Both the child and the grandchild count; texts under other containers do not.
	if strings.Join(got, "|") != "iphone 15|ipad" {
		t.Fatalf("got=%v", got)
	}
}

func TestMatchElementsInsideCombinesWithOtherPredicates(t *testing.T) {
	got := matchLabels(t, insideTestTree(), Selector{
		TextRegex: "^iphone.*",
		Inside:    &Selector{ID: "SearchBar.input"},
	})
	if strings.Join(got, "|") != "iphone 15" {
		t.Fatalf("got=%v", got)
	}
	// Once the keyword is gone from the container, nothing matches.
	cleared := insideTestTree()
	cleared[1].Label = "ipad mini"
	if got := matchLabels(t, cleared, Selector{TextRegex: "^iphone.*", Inside: &Selector{ID: "SearchBar.input"}}); len(got) != 0 {
		t.Fatalf("got=%v", got)
	}
}

func TestMatchElementsInsideExcludesTheAncestorItself(t *testing.T) {
	got, err := MatchElements(insideTestTree(), Selector{ID: "Results", Inside: &Selector{ID: "Results"}})
	if err != nil || len(got) != 0 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

func TestMatchElementsInsideIsNotSiblingOrFollowing(t *testing.T) {
	// "Footer" follows Results at depth 0; its child must not count as inside Results.
	got := matchLabels(t, insideTestTree(), Selector{Inside: &Selector{ID: "Results"}})
	if strings.Join(got, "|") != "iphone 14" {
		t.Fatalf("got=%v", got)
	}
}

func TestMatchElementsInsideNestedAndWithParentOf(t *testing.T) {
	elements := []Element{
		{ID: "screen", Depth: 0},
		{ID: "card", Depth: 1},
		{ID: "title", Label: "Hello", Depth: 2},
		{ID: "other", Label: "Hello", Depth: 1},
	}
	// inside a card that is itself inside the screen
	got, err := MatchElements(elements, Selector{
		Text:   "Hello",
		Inside: &Selector{ID: "card", Inside: &Selector{ID: "screen"}},
	})
	if err != nil || len(got) != 1 || got[0].ID != "title" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	// parentOf and inside are inverse views of the same relation.
	parents, err := MatchElements(elements, Selector{ParentOf: &Selector{ID: "title"}})
	if err != nil || len(parents) != 2 || parents[0].ID != "screen" || parents[1].ID != "card" {
		t.Fatalf("parents=%+v err=%v", parents, err)
	}
}

func TestMatchElementsInsideMatchesAncestorByRegexAndRole(t *testing.T) {
	got := matchLabels(t, insideTestTree(), Selector{
		Role:   "text",
		Inside: &Selector{Role: "list"},
	})
	if strings.Join(got, "|") != "iphone 14" {
		t.Fatalf("got=%v", got)
	}
	sections := []Element{
		{Label: "Section A", Depth: 0},
		{Label: "x", Depth: 1},
		{Label: "Other", Depth: 0},
		{Label: "x", Depth: 1},
	}
	matched, err := MatchElements(sections, Selector{Text: "x", Inside: &Selector{TextRegex: "^Section"}})
	if err != nil || len(matched) != 1 || matched[0] != sections[1] {
		t.Fatalf("got=%+v err=%v", matched, err)
	}
}

func TestSelectorInsideValidation(t *testing.T) {
	zero := 0
	cases := map[string]Selector{
		"selector_inside_missing":           {ID: "a", Inside: &Selector{}},
		"selector_inside_index_unsupported": {ID: "a", Inside: &Selector{ID: "b", Index: &zero}},
		"selector_inside_find_unsupported":  {ID: "a", Inside: &Selector{Find: "the form"}},
		"selector_regex_invalid":            {ID: "a", Inside: &Selector{TextRegex: "["}},
	}
	for want, selector := range cases {
		if _, err := MatchElements(nil, selector); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %s, got %v", want, err)
		}
	}
	// inside alone is a valid, non-empty selector
	if (Selector{Inside: &Selector{ID: "a"}}).IsZero() {
		t.Fatal("a selector with only inside must not be zero")
	}
}

func TestLoadFlowInsideInAssertNotWhereAndWait(t *testing.T) {
	root := t.TempDir()
	writeTestFlow(t, filepath.Join(root, "main.yaml"), `
steps:
  - include:
      file: search.yaml
      env:
        BAR: SearchBar.input
`)
	writeTestFlow(t, filepath.Join(root, "search.yaml"), `
steps:
  - assert: { not: { textRegex: "^iphone.*", inside: { id: "${env.BAR}" } } }
  - tap:
      where:
        text: Clear
        inside: { id: "${env.BAR}", role: textField }
  - wait:
      all:
        - text: iphone
          inside: { id: "${env.BAR}" }
`)
	flow, err := LoadFlow(filepath.Join(root, "main.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	not := flow.Steps[0].Not
	if not == nil || not.TextRegex != "^iphone.*" || not.Inside == nil || not.Inside.ID != "SearchBar.input" {
		t.Fatalf("not=%+v", not)
	}
	if got := flow.Steps[1].Where; got.Inside == nil || got.Inside.ID != "SearchBar.input" || got.Inside.Role != "textField" {
		t.Fatalf("where=%+v", got)
	}
	if all := flow.Steps[2].All; len(all) != 1 || all[0].Inside == nil || all[0].Inside.ID != "SearchBar.input" {
		t.Fatalf("wait=%+v", flow.Steps[2])
	}
	// the issue's example, evaluated the way assert does: not(matches) over the tree
	matches, err := MatchElements(insideTestTree(), not.Selector())
	if err != nil || len(matches) != 1 {
		t.Fatalf("matches=%+v err=%v", matches, err)
	}
}

func TestLoadFlowRejectsInvalidInside(t *testing.T) {
	for _, body := range []string{
		"steps:\n  - assert: { where: { text: a, inside: {} } }\n",
		"steps:\n  - assert: { where: { text: a, inside: { index: 0, id: b } } }\n",
		"steps:\n  - assert: { not: { text: a, inside: { textRegex: \"[\" } } }\n",
		"steps:\n  - tap: { where: { text: a, inside: { find: the form } } }\n",
	} {
		path := filepath.Join(t.TempDir(), "flow.yaml")
		writeTestFlow(t, path, body)
		if _, err := LoadFlow(path); err == nil {
			t.Errorf("accepted invalid inside: %q", body)
		}
	}
}

func TestSelectorInsideSurvivesCLIRoundTripAndBindings(t *testing.T) {
	selector := Selector{Text: "x", Inside: &Selector{ID: "bar", Inside: &Selector{ID: "root"}}}
	back, err := selectorFromCLI(selectorCLIArgs(selector))
	if err != nil {
		t.Fatal(err)
	}
	if back.Inside == nil || back.Inside.ID != "bar" || back.Inside.Inside == nil || back.Inside.Inside.ID != "root" {
		t.Fatalf("back=%+v", back)
	}
	subbed, err := substituteBindingsInSelector(selector, flowExecBindings{})
	if err != nil || subbed.Inside == nil || subbed.Inside.ID != "bar" {
		t.Fatalf("subbed=%+v err=%v", subbed, err)
	}
	cond, err := substituteExecBindingsInCondition(flowConditionFromSelector(selector), flowExecBindings{})
	if err != nil || cond.Inside == nil || cond.Inside.ID != "bar" {
		t.Fatalf("cond=%+v err=%v", cond, err)
	}
}
