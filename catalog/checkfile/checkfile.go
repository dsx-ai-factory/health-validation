// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package checkfile reads and writes check definitions as YAML.
//
// SPIKE: this package exists to test whether [health.CheckDefinition] can be
// authored in YAML. It decodes through the definition's JSON tags, so the
// file schema is exactly the Go struct; a production version would likely
// carry its own versioned schema instead (see
// docs/design/0003-yaml-check-definitions.md).
//
// A file holds one or more documents:
//
//	apiVersion: health-validation/v1alpha1
//	kind: CheckSet
//	metadata:
//	  name: acme-gpu-extras
//	  namespace: acme
//	checks:
//	  - id: acme.gpu_clock_capped
//	    ...
//
// Top-level keys starting with "x-" are ignored, so a file can hold YAML
// anchors that its checks merge with "<<".
//
// Check IDs are "<namespace>.<name>". Unqualified IDs belong to the built-in
// catalog, which never uses the separator, so no later built-in can take an
// ID a file already uses.
package checkfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// APIVersion is the only document version [Parse] accepts.
const APIVersion = "health-validation/v1alpha1"

// KindCheckSet is a document that carries check definitions.
const KindCheckSet = "CheckSet"

// NamespaceSeparator separates a check ID's namespace from its name.
const NamespaceSeparator = "."

// MaxIDLength caps a check ID at the length of a Kubernetes label value.
const MaxIDLength = 63

var (
	idNamespace = regexp.MustCompile(`^[a-z][a-z0-9]*$`)
	idName      = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// reservedNamespaces may be declared only by a [Trusted] document.
var reservedNamespaces = map[string]bool{"nvidia": true}

// Metadata describes one document.
type Metadata struct {
	Name string `yaml:"name" json:"name"`
	// Namespace qualifies every check ID in the document. Only a [Trusted]
	// document may omit it.
	Namespace   string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
}

// SplitID returns a check ID's namespace (empty for an unqualified ID) and
// name, or an error if the ID breaks the grammar: an optional namespace of
// lowercase letters and digits starting with a letter, one separator, and a
// lowercase snake_case name.
func SplitID(id string) (namespace, name string, err error) {
	if len(id) > MaxIDLength {
		return "", "", fmt.Errorf("check ID %q is longer than %d characters", id, MaxIDLength)
	}
	namespace, name, qualified := strings.Cut(id, NamespaceSeparator)
	if !qualified {
		namespace, name = "", id
	}
	if qualified && !idNamespace.MatchString(namespace) {
		return "", "", fmt.Errorf("check ID %q: namespace must be lowercase letters and digits, starting with a letter", id)
	}
	if !idName.MatchString(name) {
		return "", "", fmt.Errorf("check ID %q: name must be lowercase snake_case after at most one %q", id, NamespaceSeparator)
	}
	return namespace, name, nil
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

// Trusted marks the source as the built-in catalog: its definitions may
// declare NVIDIA or Community provenance, use unqualified IDs, and use a
// reserved namespace. Without it, a check that omits provenance is Private
// and one that declares NVIDIA or Community is rejected: Provenance's zero
// value is NVIDIA, and the verdict reports nvidia_endorsed from it, so an
// operator's file must not be able to claim it by leaving the field out, and
// Community means NVIDIA-reviewed, which nothing in a file can prove.
func Trusted() Option { return func(o *options) { o.trusted = true } }

// Parse decodes every document in data. source names the data in errors.
// It rejects unknown fields, an unsupported apiVersion or kind, a check ID
// outside the document's namespace, and any definition that fails
// [health.CheckDefinition.Validate]. CEL compilation, duplicate IDs, and
// whether dependencies name registered checks are left to registration.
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
	metadataLine := root.Line
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		at := fmt.Sprintf("%s:%d", source, key.Line)
		switch {
		case key.Value == "apiVersion":
			apiVersion = value.Value
		case key.Value == "kind":
			kind = value.Value
		case key.Value == "metadata":
			metadataLine = key.Line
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
	if err := checkNamespace(set.Metadata.Namespace, o); err != nil {
		return Set{}, fmt.Errorf("%s:%d: metadata.namespace: %w", source, metadataLine, err)
	}

	for i, node := range checks.Content {
		at := fmt.Sprintf("%s:%d", source, node.Line)
		cd, err := decodeCheck(node, set.Metadata.Namespace, o)
		if err != nil {
			return Set{}, fmt.Errorf("%s: checks[%d]: %w", at, i, err)
		}
		set.Checks = append(set.Checks, Definition{Source: at, Check: cd})
	}
	return set, nil
}

func checkNamespace(namespace string, o options) error {
	switch {
	case namespace == "" && !o.trusted:
		return errors.New("required: unqualified check IDs belong to the built-in catalog")
	case namespace == "":
		return nil
	case !idNamespace.MatchString(namespace):
		return fmt.Errorf("%q must be lowercase letters and digits, starting with a letter", namespace)
	case reservedNamespaces[namespace] && !o.trusted:
		return fmt.Errorf("%q is reserved", namespace)
	}
	return nil
}

// decodeCheck converts one YAML check to JSON and decodes it through the
// definition's JSON tags and enum unmarshalers, rejecting unknown fields
// at every level.
func decodeCheck(node *yaml.Node, namespace string, o options) (health.CheckDefinition, error) {
	var raw map[string]any
	if err := node.Decode(&raw); err != nil {
		return health.CheckDefinition{}, err
	}
	id, _ := raw["id"].(string)
	if id == "" {
		return health.CheckDefinition{}, errors.New("id is required")
	}
	got, _, err := SplitID(id)
	if err != nil {
		return health.CheckDefinition{}, err
	}
	if got != namespace {
		if namespace == "" {
			return health.CheckDefinition{}, fmt.Errorf("check %q: a document without metadata.namespace holds only unqualified IDs", id)
		}
		return health.CheckDefinition{}, fmt.Errorf("check %q: ID must be %s%s<name>", id, namespace, NamespaceSeparator)
	}

	switch p, set := raw["provenance"]; {
	case !set:
		raw["provenance"] = "private"
	case p == "nvidia" && !o.trusted:
		return health.CheckDefinition{}, fmt.Errorf("check %q: provenance nvidia is reserved for the built-in catalog", id)
	case p == "community" && !o.trusted:
		return health.CheckDefinition{}, fmt.Errorf("check %q: provenance community is reserved until a pack's review can be verified", id)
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
	for _, dep := range cd.Dependencies {
		if _, _, err := SplitID(dep); err != nil {
			return health.CheckDefinition{}, fmt.Errorf("check %q: dependencies: %w", id, err)
		}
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
