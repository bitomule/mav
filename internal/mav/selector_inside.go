package mav

import (
	"fmt"
	"regexp"
)

// `inside` is the complement of `parentOf`: where parentOf selects a container
// by what it holds, inside selects an element by what holds it. The element
// matches when at least one of its ancestors (parent, grandparent, ...)
// satisfies the nested selector. The element itself never counts as its own
// ancestor.
//
// The nested selector is evaluated against the FULL tree, so it can itself use
// `near`, `bounds` or another `inside`. It is an existence check, so `index`
// (an ordinal among matches) and `find` (a question for a model) have no
// meaning inside it and are refused instead of being silently ignored.

// validateInsideSelector checks the nested ancestor selector of an `inside`.
func validateInsideSelector(inside Selector) error {
	if inside.IsZero() {
		return fmt.Errorf("selector_inside_missing")
	}
	if inside.Index != nil {
		return fmt.Errorf("selector_inside_index_unsupported")
	}
	if inside.Find != "" {
		return fmt.Errorf("selector_inside_find_unsupported")
	}
	return inside.Validate()
}

// elementInside reports whether any ancestor of elements[index] matches
// ancestor. Depth is read from the flattened pre-order tree: scanning backwards,
// every element whose Depth is lower than all those seen so far is an ancestor.
func elementInside(elements []Element, index int, ancestor Selector) bool {
	var rx *regexp.Regexp
	if ancestor.TextRegex != "" {
		compiled, err := regexp.Compile(ancestor.TextRegex)
		if err != nil {
			return false
		}
		rx = compiled
	}
	depth := elements[index].Depth
	for i := index - 1; i >= 0 && depth > 0; i-- {
		if elements[i].Depth >= depth {
			continue
		}
		depth = elements[i].Depth
		if matchesElement(elements, i, elements[i], ancestor, rx) {
			return true
		}
	}
	return false
}
