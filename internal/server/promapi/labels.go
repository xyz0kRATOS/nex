package promapi

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
)

type label struct{ name, value string }

// labels is a label set sorted by name, without empty values.
type labels []label

func labelsFromMap(m map[string]string) labels {
	out := make(labels, 0, len(m))
	for k, v := range m {
		if v != "" {
			out = append(out, label{k, v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (ls labels) get(name string) string {
	for _, l := range ls {
		if l.name == name {
			return l.value
		}
	}
	return ""
}

// key is a unique string for the set, usable as a map key.
func (ls labels) key() string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.name)
		b.WriteByte(0xff)
		b.WriteString(l.value)
		b.WriteByte(0xfe)
	}
	return b.String()
}

func (ls labels) drop(names ...string) labels {
	out := make(labels, 0, len(ls))
	for _, l := range ls {
		if !slices.Contains(names, l.name) {
			out = append(out, l)
		}
	}
	return out
}

func (ls labels) keep(names ...string) labels {
	out := make(labels, 0, len(names))
	for _, l := range ls {
		if slices.Contains(names, l.name) {
			out = append(out, l)
		}
	}
	return out
}

func (ls labels) with(name, value string) labels {
	out := ls.drop(name)
	if value != "" {
		out = append(out, label{name, value})
		sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	}
	return out
}

func (ls labels) less(o labels) bool {
	for i := 0; i < len(ls) && i < len(o); i++ {
		if ls[i].name != o[i].name {
			return ls[i].name < o[i].name
		}
		if ls[i].value != o[i].value {
			return ls[i].value < o[i].value
		}
	}
	return len(ls) < len(o)
}

func (ls labels) matches(ms []*matcher) bool {
	for _, m := range ms {
		if !m.matches(ls.get(m.name)) {
			return false
		}
	}
	return true
}

// MarshalJSON renders the set as a JSON object.
func (ls labels) MarshalJSON() ([]byte, error) {
	m := make(map[string]string, len(ls))
	for _, l := range ls {
		m[l.name] = l.value
	}
	return json.Marshal(m)
}
