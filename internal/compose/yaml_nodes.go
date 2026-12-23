package compose

import "go.yaml.in/yaml/v3"

// Reading compose files as YAML nodes. Compose resolves anchors, aliases
// and merge keys (`<<: *common`) before it looks at anything, so every
// reader here has to as well. A volume or env_file that sits behind an
// alias is just as real as one written out in place.
//
// Aliases are followed when a value is read, never expanded into copies,
// so a file built to blow up when expanded costs nothing here.

// Pair is one key and value of a mapping, with aliases followed.
type Pair struct {
	Key   string
	Value *yaml.Node
}

// YAMLRoot parses text and returns its top-level node, or nil for an
// empty file.
func YAMLRoot(text []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(text, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	return followAlias(doc.Content[0]), nil
}

func followAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// isMerge matches the merge key the way the YAML package itself does.
func isMerge(k *yaml.Node) bool {
	return k.Kind == yaml.ScalarNode && k.Value == "<<" && (k.Tag == "" || k.Tag == "!" || k.ShortTag() == "!!merge")
}

// Pairs lists a mapping's keys and values with merge keys applied: a key
// written in the mapping wins over a merged one, and an earlier merge over
// a later one. It is empty for anything but a mapping.
func Pairs(m *yaml.Node) []Pair {
	var out []Pair
	seen := map[string]bool{}
	visited := map[*yaml.Node]bool{} // a mapping can merge itself, or one mapping many times
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		n = followAlias(n)
		if n == nil || n.Kind != yaml.MappingNode || visited[n] {
			return
		}
		visited[n] = true
		var merges []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := followAlias(n.Content[i]), followAlias(n.Content[i+1])
			if isMerge(k) {
				merges = append(merges, v)
				continue
			}
			if !seen[k.Value] {
				seen[k.Value] = true
				out = append(out, Pair{Key: k.Value, Value: v})
			}
		}
		for _, v := range merges {
			if v.Kind == yaml.SequenceNode {
				for _, it := range v.Content {
					walk(it)
				}
				continue
			}
			walk(v)
		}
	}
	walk(m)
	return out
}

// MapValue returns the value of key in a mapping, or nil.
func MapValue(m *yaml.Node, key string) *yaml.Node {
	for _, p := range Pairs(m) {
		if p.Key == key {
			return p.Value
		}
	}
	return nil
}

// Items lists a sequence's entries with aliases followed. It is empty for
// anything but a sequence.
func Items(n *yaml.Node) []*yaml.Node {
	n = followAlias(n)
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil
	}
	out := make([]*yaml.Node, len(n.Content))
	for i, it := range n.Content {
		out[i] = followAlias(it)
	}
	return out
}

// Scalar returns a scalar node's text, or "" for anything else.
func Scalar(n *yaml.Node) string {
	if n = followAlias(n); n != nil && n.Kind == yaml.ScalarNode {
		return n.Value
	}
	return ""
}
