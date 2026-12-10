// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package checkfile reads and writes check definitions as YAML.
//
// SPIKE: this package exists to test whether [health.CheckDefinition] can be
// authored in YAML. It decodes through the definition's JSON tags, so the
// file schema is exactly the Go struct; a production version would likely
// carry its own versioned schema instead (see docs/design).
//
// A file holds one or more documents:
//
//	apiVersion: health-validation/v1alpha1
//	kind: CheckSet
//	metadata:
//	  name: acme-gpu-extras
//	checks:
//	  - id: acme_gpu_clock_capped
//	    ...
//
// Top-level keys starting with "x-" are ignored, so a file can hold YAML
// anchors that its checks merge with "<<".
package checkfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// APIVersion is the only document version [Parse] accepts.
const APIVersion = "health-validation/v1alpha1"

// KindCheckSet is a document that carries check definitions.
const KindCheckSet = "CheckSet"

// Metadata describes one document.
type Metadata struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
}

// Definition is one parsed check and where it came from.
type Definition struct {
	// Source is "file:line" of the check's entry, for error messages.
	Source string
	Check  health.CheckDefinition
}

// Set is one parsed document.
type Set struct {
	Metadata Metadata
	Checks   []Definition
}

type options struct {
	trusted bool
}

// Option configures [Parse].
type Option func(*options)

// Trusted lets definitions declare NVIDIA provenance. Without it, a check
// that omits provenance is Private and one that declares NVIDIA is
// rejected: Provenance's zero value is NVIDIA, and the verdict reports
// nvidia_endorsed from it, so an operator's file must not be able to claim
// it by leaving the field out.
func Trusted() Option { return func(o *options) { o.trusted = true } }

// Parse decodes every document in data. source names the data in errors.
// It rejects unknown fields, an unsupported apiVersion or kind, and any
// definition that fails [health.CheckDefinition.Validate]. CEL compilation
// and duplicate IDs are checked when the definitions are registered.
func Parse(source string, data []byte, opts ...Option) ([]Set, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	var sets []Set
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		set, err := parseDocument(source, &doc, o)
		if err != nil {
			return nil, err
		}
		sets = append(sets, set)
	}
	if len(sets) == 0 {
		return nil, fmt.Errorf("%s: no documents", source)
	}
	return sets, nil
}

func parseDocument(source string, doc *yaml.Node, o options) (Set, error) {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return Set{}, fmt.Errorf("%s:%d: document must be a mapping", source, doc.Line)
	}
	root := doc.Content[0]

	var set Set
	var apiVersion, kind string
	var checks *yaml.Node
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		at := fmt.Sprintf("%s:%d", source, key.Line)
		switch {
		case key.Value == "apiVersion":
			apiVersion = value.Value
		case key.Value == "kind":
			kind = value.Value
		case key.Value == "metadata":
			if err := decodeStrict(value, &set.Metadata); err != nil {
				return Set{}, fmt.Errorf("%s: metadata: %w", at, err)
			}
		case key.Value == "checks":
			checks = value
		case strings.HasPrefix(key.Value, "x-"):
			// Extension fields hold anchors; they are not definitions.
		default:
			return Set{}, fmt.Errorf("%s: unknown field %q", at, key.Value)
		}
	}
	if apiVersion != APIVersion {
		return Set{}, fmt.Errorf("%s:%d: apiVersion %q is not supported, want %q", source, root.Line, apiVersion, APIVersion)
	}
	if kind != KindCheckSet {
		return Set{}, fmt.Errorf("%s:%d: kind %q is not supported, want %q", source, root.Line, kind, KindCheckSet)
	}
	if checks == nil || checks.Kind != yaml.SequenceNode {
		return Set{}, fmt.Errorf("%s:%d: checks must be a list", source, root.Line)
	}

	for i, node := range checks.Content {
		at := fmt.Sprintf("%s:%d", source, node.Line)
		cd, err := decodeCheck(node, o)
		if err != nil {
			return Set{}, fmt.Errorf("%s: checks[%d]: %w", at, i, err)
		}
		set.Checks = append(set.Checks, Definition{Source: at, Check: cd})
	}
	return set, nil
}

// decodeCheck converts one YAML check to JSON and decodes it through the
// definition's JSON tags and enum unmarshalers, rejecting unknown fields
// at every level.
func decodeCheck(node *yaml.Node, o options) (health.CheckDefinition, error) {
	var raw map[string]any
	if err := node.Decode(&raw); err != nil {
		return health.CheckDefinition{}, err
	}
	id, _ := raw["id"].(string)
	if id == "" {
		return health.CheckDefinition{}, errors.New("id is required")
	}

	switch p, set := raw["provenance"]; {
	case !set:
		raw["provenance"] = "private"
	case p == "nvidia" && !o.trusted:
		return health.CheckDefinition{}, fmt.Errorf("check %q: provenance nvidia is reserved for the built-in catalog", id)
	}

	js, err := json.Marshal(raw)
	if err != nil {
		return health.CheckDefinition{}, fmt.Errorf("check %q: %w", id, err)
	}
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	var cd health.CheckDefinition
	if err := dec.Decode(&cd); err != nil {
		return health.CheckDefinition{}, fmt.Errorf("check %q: %w", id, err)
	}
	if err := cd.Validate(); err != nil {
		return health.CheckDefinition{}, err
	}
	return cd, nil
}

func decodeStrict(node *yaml.Node, out any) error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(node); err != nil {
		return err
	}
	dec := yaml.NewDecoder(&buf)
	dec.KnownFields(true)
	return dec.Decode(out)
}
