// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

const cpuFloorCheckFile = `apiVersion: health-validation/v1alpha1
kind: CheckSet
metadata: {name: acme-cpu}
checks:
  - id: acme_cpu_online_floor
    name: ACME online CPU floor
    description: Warns when fewer CPUs are online than the fleet expects.
    category: cpu
    maturity_level: stable
    execution_contexts: [OPERATOR_INFRA, TENANT_GUEST]
    required_signals: [online_cpu_count]
    thresholds:
      min_online_cpus:
        value: 64
        value_type: INT64
        value_min: 1
        category: DEFAULT
        description: Fewest online CPUs the fleet expects.
    rules:
      - expression: online_cpu_count < min_online_cpus
        severity: WARNING
        message: "Only ${online_cpu_count} CPUs online, expected at least ${min_online_cpus}."
        recommended_action: {operational_state: monitor}
`

func runWithCheckFiles(t *testing.T, args ...string) health.CheckVerdict {
	t.Helper()
	a := baseTestApp()
	var audit nopWriteCloser
	a.openJournal = func() (io.WriteCloser, error) { return &audit, nil }
	withCleanLinkFlap(a)
	withCleanXid(withCPU(a, healthyCPU()))

	var stdout, stderr bytes.Buffer
	a.runCommand(append([]string{"--node-id", "n1"}, args...), &stdout, &stderr)
	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stderr = %s", err, stderr.String())
	}
	for _, v := range verdict.CheckResults {
		if v.CheckID == "acme_cpu_online_floor" {
			return v
		}
	}
	t.Fatalf("acme_cpu_online_floor verdict not found; stderr = %s", stderr.String())
	return health.CheckVerdict{}
}

func TestRunLoadsChecksFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "acme.yaml")
	if err := os.WriteFile(path, []byte(cpuFloorCheckFile), 0o600); err != nil {
		t.Fatal(err)
	}

	v := runWithCheckFiles(t, "--checks", path)
	if v.Severity != health.Warning || v.NVIDIAEndorsed {
		t.Errorf("severity = %v, endorsed = %v; want WARNING from a private check", v.Severity, v.NVIDIAEndorsed)
	}
}

// A config names check files relative to itself and overrides their
// thresholds like any other check's.
func TestConfigCheckFilesAndOverrides(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "acme.yaml"), []byte(cpuFloorCheckFile), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(config, []byte("check_files: [acme.yaml]\nchecks:\n  acme_cpu_online_floor:\n    min_online_cpus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	v := runWithCheckFiles(t, "--config", config)
	if v.Severity != health.Pass {
		t.Errorf("severity = %v, want PASS once the override lowers the floor", v.Severity)
	}
}

type nopWriteCloser struct{ bytes.Buffer }

func (*nopWriteCloser) Close() error { return nil }
