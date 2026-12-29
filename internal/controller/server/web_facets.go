package server

import (
	"net/url"
	"sort"
)

// facetSpec is one checkbox group of a list's left panel (docs/webui.md 6.0): the values to
// offer first (Fixed, in order), and how an item gives its value. Values the items have that
// Fixed lacks are added after it, sorted. No box checked, or all of them, means no filter.
type facetSpec[T any] struct {
	Key, Label string
	Fixed      []facetValue
	Of         func(T) string
	Label1     func(string) string // the label of a value not in Fixed; nil shows the value
}

// buildFacets counts each value among the items that pass the other groups and keep, and returns
// the groups with the boxes checked as asked (q[Key]) and the items that pass every group.
func buildFacets[T any](items []T, q url.Values, specs []facetSpec[T], keep func(T) bool) ([]facet, []T) {
	sel := make([]map[string]bool, len(specs))
	for i, sp := range specs {
		if vs := q[sp.Key]; len(vs) > 0 {
			sel[i] = map[string]bool{}
			for _, v := range vs {
				sel[i][v] = true
			}
		}
	}
	pass := func(it T, skip int) bool {
		if keep != nil && !keep(it) {
			return false
		}
		for i, sp := range specs {
			if i != skip && sel[i] != nil && !sel[i][sp.Of(it)] {
				return false
			}
		}
		return true
	}
	facets := make([]facet, len(specs))
	for i, sp := range specs {
		vals := append([]facetValue(nil), sp.Fixed...)
		known := map[string]bool{}
		for _, v := range vals {
			known[v.Value] = true
		}
		var extra []string
		for _, it := range items {
			if v := sp.Of(it); v != "" && !known[v] {
				known[v] = true
				extra = append(extra, v)
			}
		}
		for v := range sel[i] { // a value asked for that no item has: still shown, checked
			if !known[v] {
				known[v] = true
				extra = append(extra, v)
			}
		}
		sort.Strings(extra)
		for _, v := range extra {
			label := v
			if sp.Label1 != nil {
				label = sp.Label1(v)
			}
			vals = append(vals, facetValue{Value: v, Label: label})
		}
		for k := range vals {
			for _, it := range items {
				if pass(it, i) && sp.Of(it) == vals[k].Value {
					vals[k].Count++
				}
			}
			vals[k].Checked = sel[i] == nil || sel[i][vals[k].Value]
		}
		facets[i] = facet{Key: sp.Key, Label: sp.Label, Values: vals}
	}
	var shown []T
	for _, it := range items {
		if pass(it, -1) {
			shown = append(shown, it)
		}
	}
	return facets, shown
}

// envFacet is the env group every list has, prod first.
func envFacet[T any](of func(T) string, global bool) facetSpec[T] {
	vals := []facetValue{{Value: "prod", Label: "prod"}, {Value: "stg", Label: "stg"}, {Value: "dev", Label: "dev"}}
	if global {
		vals = append(vals, facetValue{Value: "global", Label: "전역"})
	}
	return facetSpec[T]{Key: "env", Label: "env", Fixed: vals, Of: of}
}

// panelLinks are a list's right panel links (docs/webui.md 6.0, the list rule): a row's URL
// opens its panel (?sel=<id>) with the list's filters and page kept, and the list's URL closes it.
func panelLinks(base string, q url.Values) (row func(id string) string, list string) {
	keep := cloneValues(q)
	keep.Del("sel")
	list = base
	if enc := keep.Encode(); enc != "" {
		list += "?" + enc
	}
	return func(id string) string {
		k := cloneValues(keep)
		k.Set("sel", id)
		return base + "?" + k.Encode()
	}, list
}
