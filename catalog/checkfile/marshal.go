// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package checkfile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// checkKeyOrder is the order Marshal writes a check's fields in, so a
// reader meets the identity and routing before the rules. Fields not
// listed follow in struct order.
var checkKeyOrder = []string{
	"id", "name", "description", "category", "provenance", "maturity_level",
	"architectures", "execution_contexts", "execution_class", "scheduling_cadence",
	"condition_scope", "dependencies", "required_signals", "thresholds",
	"recommended_action", "rules",
}

// Marshal writes defs as one CheckSet document. Null and empty fields are
// left out; Parse reads them back as the same zero values.
func Marshal(meta Metadata, defs []health.CheckDefinition) ([]byte, error) {
	checks := &yaml.Node{Kind: yaml.SequenceNode}
	for _, cd := range defs {
		js, err := json.Marshal(cd)
		if err != nil {
			return nil, fmt.Errorf("check %q: %w", cd.ID, err)
		}
		dec := json.NewDecoder(bytes.NewReader(js))
		dec.UseNumber()
		node, err := jsonToNode(dec)
		if err != nil {
			return nil, fmt.Errorf("check %q: %w", cd.ID, err)
		}
		reorder(node, checkKeyOrder)
		checks.Content = append(checks.Content, node)
	}

	root := &yaml.Node{Kind: yaml.MappingNode}
	add := func(key string, value *yaml.Node) {
		root.Content = append(root.Content, scalar(key), value)
	}
	add("apiVersion", scalar(APIVersion))
	add("kind", scalar(KindCheckSet))
	metaNode := &yaml.Node{}
	if err := metaNode.Encode(meta); err != nil {
		return nil, err
	}
	add("metadata", metaNode)
	add("checks", checks)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	return buf.Bytes(), enc.Close()
}

func scalar(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: v} }

// keepEmpty names the keys whose empty value differs from an absent one: an
// empty threshold value is a value, an absent one must be overridden.
var keepEmpty = map[string]bool{"value": true}

// jsonToNode reads one JSON value, keeping object key order. It drops null
// and empty containers, except under keepEmpty keys.
func jsonToNode(dec *json.Decoder) (*yaml.Node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			n := &yaml.Node{Kind: yaml.MappingNode}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key := keyTok.(string)
				value, err := jsonToNode(dec)
				if err != nil {
					return nil, err
				}
				if value != nil && (len(value.Content) > 0 || value.Kind == yaml.ScalarNode || keepEmpty[key]) {
					n.Content = append(n.Content, scalar(key), value)
				}
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return n, nil
		case '[':
			n := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
			for dec.More() {
				value, err := jsonToNode(dec)
				if err != nil {
					return nil, err
				}
				if value == nil {
					continue
				}
				if value.Kind != yaml.ScalarNode || len(value.Value) > 40 {
					n.Style = 0
				}
				n.Content = append(n.Content, value)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return n, nil
		}
	case string:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: t}, nil
	case json.Number:
		tag := "!!int"
		if _, err := t.Int64(); err != nil {
			tag = "!!float"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: t.String()}, nil
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: fmt.Sprint(t)}, nil
	case nil:
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected JSON token %v", tok)
}

// reorder sorts a mapping node's keys by order; unlisted keys keep their
// relative order after the listed ones.
func reorder(n *yaml.Node, order []string) {
	type pair struct{ key, value *yaml.Node }
	pairs := make([]pair, 0, len(n.Content)/2)
	for i := 0; i < len(n.Content); i += 2 {
		pairs = append(pairs, pair{n.Content[i], n.Content[i+1]})
	}
	rank := func(key string) int {
		if i := slices.Index(order, key); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(pairs, func(a, b pair) int { return rank(a.key.Value) - rank(b.key.Value) })
	n.Content = n.Content[:0]
	for _, p := range pairs {
		n.Content = append(n.Content, p.key, p.value)
	}
}
