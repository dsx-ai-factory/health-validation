// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package checkfile_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/cpu"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/gpu"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
	"github.com/dsx-ai-factory/health-validation/catalog/node"
	"github.com/dsx-ai-factory/health-validation/catalog/nvlink"
	"github.com/dsx-ai-factory/health-validation/catalog/pcie"
	"github.com/dsx-ai-factory/health-validation/catalog/xid"
)

// SPIKE: would registration-time CEL type checking work? Types come from
// the measurement struct fields (and derived signals) and the thresholds'
// declared ValueType, instead of today's DynType for everything.

var measurementTypes = []health.Measurement{
	cpu.CPUMeasurement{},
	gpu.GPUMeasurement{},
	node.NodeMeasurement{},
	nvlink.NVLinkMeasurement{},
	infiniband.LinkFlapMeasurement{},
	infiniband.PortMeasurement{},
	pcie.LinkMeasurement{},
	pcie.RDMATopoMeasurement{},
	xid.XidMeasurement{},
	dcgmhealth.GPUMeasurement{},
	dcgmhealth.NVLinkMeasurement{},
	dcgmhealth.PCIeMeasurement{},
}

// signalTypes maps each signal a measurement type carries to its Go type.
func signalTypes(m health.Measurement) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	t := reflect.TypeOf(m)
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		out[name] = f.Type
	}
	if d, ok := m.(health.DerivedSignaler); ok {
		for name, v := range d.DerivedSignals(health.Host{}) {
			out[name] = reflect.TypeOf(v)
		}
	}
	return out
}

func celType(t reflect.Type) *cel.Type {
	if t == nil {
		return cel.DynType
	}
	switch t.Kind() {
	case reflect.Bool:
		return cel.BoolType
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return cel.IntType
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return cel.UintType
	case reflect.Float32, reflect.Float64:
		return cel.DoubleType
	case reflect.String:
		return cel.StringType
	case reflect.Map:
		return cel.MapType(celType(t.Key()), celType(t.Elem()))
	case reflect.Slice:
		return cel.ListType(celType(t.Elem()))
	}
	return cel.DynType // structs, pointers, interfaces
}

func thresholdType(tt health.ThresholdType) *cel.Type {
	switch tt {
	case health.ThresholdInt64:
		return cel.IntType
	case health.ThresholdFloat64:
		return cel.DoubleType
	case health.ThresholdBool:
		return cel.BoolType
	case health.ThresholdString:
		return cel.StringType
	case health.ThresholdStringList:
		return cel.ListType(cel.StringType)
	}
	return cel.DynType
}

// typedEnv declares cd's inputs with types from the measurement type that
// feeds it, or returns nil when none does.
func typedEnv(t *testing.T, cd *health.CheckDefinition) *cel.Env {
	t.Helper()
	for _, m := range measurementTypes {
		if m.Category() != cd.Category {
			continue
		}
		types := signalTypes(m)
		opts := []cel.EnvOption{cel.CrossTypeNumericComparisons(true)}
		feeds := true
		for _, s := range cd.RequiredSignals {
			typ, ok := types[s]
			if !ok {
				feeds = false
				break
			}
			opts = append(opts, cel.Variable(s, celType(typ)))
		}
		if !feeds {
			continue
		}
		for name, spec := range cd.Thresholds {
			opts = append(opts, cel.Variable(name, thresholdType(spec.ValueType)))
		}
		env, err := cel.NewEnv(opts...)
		require.NoError(t, err)
		return env
	}
	return nil
}

func compileBool(env *cel.Env, expression string) error {
	ast, iss := env.Compile(expression)
	if iss.Err() != nil {
		return iss.Err()
	}
	if !ast.OutputType().IsAssignableType(cel.BoolType) {
		return assert.AnError
	}
	return nil
}

func TestBuiltinRulesTypeCheck(t *testing.T) {
	var rules, failed int
	for _, cd := range catalog.New().List(catalog.Filter{}) {
		env := typedEnv(t, cd)
		require.NotNil(t, env, "no measurement type feeds %s", cd.ID)
		for _, r := range cd.Rules {
			rules++
			if err := compileBool(env, r.Expression); err != nil {
				failed++
				t.Errorf("%s: %q: %v", cd.ID, r.Expression, err)
			}
		}
	}
	t.Logf("%d rules type-checked, %d failed", rules, failed)
}

func TestTypedCELCatchesMistakesAtLoad(t *testing.T) {
	defs := parseFile(t, "acme-gpu.yaml")
	env := typedEnv(t, &defs[0])
	require.NotNil(t, env)

	assert.NoError(t, compileBool(env, "enforced_power_limit_w < min_enforced_power_limit_w"))
	assert.NoError(t, compileBool(env, "enforced_power_limit_w < 600"), "int literal against double")
	assert.ErrorContains(t, compileBool(env, `enforced_power_limit_w < "600"`), "no matching overload")
	assert.ErrorContains(t, compileBool(env, "gpu_id + 1 > 0"), "no matching overload")
}
