// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package checkfile_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/checkfile"
	"github.com/dsx-ai-factory/health-validation/catalog/gpu"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/xid"
)

func parseFile(t *testing.T, name string, opts ...checkfile.Option) []health.CheckDefinition {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	sets, err := checkfile.Parse(name, data, opts...)
	require.NoError(t, err)
	var defs []health.CheckDefinition
	for _, s := range sets {
		for _, d := range s.Checks {
			defs = append(defs, d.Check)
		}
	}
	return defs
}

func register(t *testing.T, c *catalog.Catalog, defs []health.CheckDefinition) {
	t.Helper()
	for _, cd := range defs {
		require.NoError(t, c.Register(cd), cd.ID)
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	require.NoError(t, err)
	return string(b)
}

// Every built-in check, the generated Xid and DCGM families included,
// survives YAML and registers to the same definition. Set
// CHECKFILE_EXPORT_DIR to also write the YAML out for inspection.
func TestBuiltinChecksRoundTrip(t *testing.T) {
	builtin := catalog.New().List(catalog.Filter{})
	defs := make([]health.CheckDefinition, len(builtin))
	for i, cd := range builtin {
		defs[i] = *cd
	}

	data, err := checkfile.Marshal(checkfile.Metadata{Name: "builtin"}, defs)
	require.NoError(t, err)
	if dir := os.Getenv("CHECKFILE_EXPORT_DIR"); dir != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "builtin.yaml"), data, 0o644))
	}

	sets, err := checkfile.Parse("builtin.yaml", data, checkfile.Trusted())
	require.NoError(t, err)
	c := catalog.NewEmpty()
	for _, d := range sets[0].Checks {
		require.NoError(t, c.Register(d.Check), d.Source)
	}

	got := c.List(catalog.Filter{})
	require.Len(t, got, len(builtin))
	for i := range builtin {
		assert.Equal(t, asJSON(t, builtin[i]), asJSON(t, got[i]), builtin[i].ID)
	}
	t.Logf("%d checks, %d lines of YAML", len(defs), strings.Count(string(data), "\n"))
}

// Hand-written anchors reproduce the Go-generated Xid definitions exactly.
func TestCompactXidMatchesBuiltin(t *testing.T) {
	builtin := catalog.New()
	for _, cd := range parseFile(t, "xid-compact.yaml", checkfile.Trusted()) {
		want, err := builtin.Get(cd.ID)
		require.NoError(t, err)
		c := catalog.NewEmpty()
		require.NoError(t, c.Register(cd))
		got, err := c.Get(cd.ID)
		require.NoError(t, err)
		assert.Equal(t, asJSON(t, want), asJSON(t, got), cd.ID)
	}
}

func TestProvenance(t *testing.T) {
	defs := parseFile(t, "acme-gpu.yaml")
	assert.Equal(t, health.Private, defs[0].Provenance, "omitted provenance must not read as NVIDIA")

	_, err := checkfile.Parse("x.yaml", mustRead(t, "xid-compact.yaml"))
	assert.ErrorContains(t, err, "provenance nvidia is reserved")
}

func TestStrictErrorsNameTheLine(t *testing.T) {
	doc := `apiVersion: health-validation/v1alpha1
kind: CheckSet
metadata: {name: typo}
checks:
  - id: typo_check
    category: gpu
    required_signals: [gpu_id]
    rules:
      - expression: "true"
        severty: CRITICAL
`
	_, err := checkfile.Parse("typo.yaml", []byte(doc))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "typo.yaml:5")
	assert.Contains(t, err.Error(), `unknown field "severty"`)

	_, err = checkfile.Parse("v.yaml", []byte(strings.Replace(doc, "v1alpha1", "v9", 1)))
	assert.ErrorContains(t, err, `apiVersion "health-validation/v9" is not supported`)
}

// A private check reading built-in signals extends the stock catalog and
// evaluates with no Go.
func TestPrivateCheckExtendsCatalog(t *testing.T) {
	c := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	register(t, c, parseFile(t, "acme-gpu.yaml"))

	m := gpu.GPUMeasurement{GPUID: "GPU-1", EnforcedPowerLimitW: 500}
	v, err := c.Evaluate("acme_gpu_power_limit_floor", m)
	require.NoError(t, err)
	assert.Equal(t, health.Warning, v.Severity)
	assert.False(t, v.NVIDIAEndorsed)
	assert.Equal(t, []string{"GPU GPU-1: enforced power limit 500 W is below 600 W."}, v.Messages)
	assert.Equal(t, health.MonitorWith("acme_open_ticket"), v.RecommendedAction)
}

// HURDLE: Xid coverage is computed from the Go tables, so a code a YAML
// check covers is still reported by gpu_xid_unknown, and the custom check's
// observed values are not scoped to its code.
func TestCustomXidCodeIsStillReportedUnknown(t *testing.T) {
	c := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	register(t, c, parseFile(t, "xid-custom.yaml"))

	m := xid.XidMeasurement{
		GPUID:      "GPU-1",
		PCIAddress: "0000:01:00",
		XidCounts:  map[int64]int64{999: 1, 13: 1},
		Events: []xid.XidEvent{
			{XidCode: 999, Message: "NVRM: Xid (PCI:0000:01:00): 999, vendor"},
			{XidCode: 13, Message: "NVRM: Xid (PCI:0000:01:00): 13, Graphics Exception"},
		},
		EventCount: 2,
	}
	custom, err := c.Evaluate("acme_gpu_xid_999", m)
	require.NoError(t, err)
	assert.Equal(t, health.Critical, custom.Severity)
	assert.Len(t, custom.ObservedValues["events"], 2, "unscoped: the custom check also reports Xid 13's event")

	unknown, err := c.Evaluate("gpu_xid_unknown", m)
	require.NoError(t, err)
	assert.Equal(t, health.Warning, unknown.Severity, "Xid 999 is double-reported as unknown")
}

// HURDLE: a CEL runtime error in any one check fails the whole batch, so
// one bad third-party rule costs the node its verdict. Registration cannot
// catch a missing map key.
func TestCELRuntimeErrorFailsTheBatch(t *testing.T) {
	doc := strings.Replace(string(mustRead(t, "xid-custom.yaml")),
		"999 in xid_counts && xid_counts[999] >= occurrences", "xid_counts[999] >= occurrences", 1)
	sets, err := checkfile.Parse("unguarded.yaml", []byte(doc))
	require.NoError(t, err)

	c := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	require.NoError(t, c.Register(sets[0].Checks[0].Check), "registration accepts the rule")

	m := xid.XidMeasurement{GPUID: "GPU-1", XidCounts: map[int64]int64{13: 1}}
	_, err = c.EvaluateAll(m)
	assert.ErrorContains(t, err, "no such key")
}

// CEL variables are declared dyn, so registration cannot see that a rule
// compares a signal against the wrong type; it surfaces only at evaluation.
func TestCELTypeErrorsSurfaceAtEvaluation(t *testing.T) {
	doc := strings.Replace(string(mustRead(t, "acme-gpu.yaml")),
		"enforced_power_limit_w < min_enforced_power_limit_w", `enforced_power_limit_w < "600"`, 1)
	sets, err := checkfile.Parse("types.yaml", []byte(doc))
	require.NoError(t, err)

	c := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	require.NoError(t, c.Register(sets[0].Checks[0].Check), "registration accepts double < string")

	_, err = c.Evaluate("acme_gpu_power_limit_floor", gpu.GPUMeasurement{GPUID: "GPU-1", EnforcedPowerLimitW: 500})
	assert.ErrorContains(t, err, "no such overload")

	// Mixed int/double comparison is fine at runtime.
	doc = strings.Replace(string(mustRead(t, "acme-gpu.yaml")),
		"enforced_power_limit_w < min_enforced_power_limit_w", "enforced_power_limit_w < 600", 1)
	sets, err = checkfile.Parse("mixed.yaml", []byte(doc))
	require.NoError(t, err)
	c = catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	require.NoError(t, c.Register(sets[0].Checks[0].Check))
	v, err := c.Evaluate("acme_gpu_power_limit_floor", gpu.GPUMeasurement{GPUID: "GPU-1", EnforcedPowerLimitW: 500})
	require.NoError(t, err)
	assert.Equal(t, health.Warning, v.Severity)
}

func mustRead(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return data
}
