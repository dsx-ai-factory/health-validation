// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

const cpuFloorCheckID = "acme.cpu_online_floor"

const cpuFloorCheckFile = `apiVersion: health-validation/v1alpha1
kind: CheckSet
metadata: {name: acme-cpu, namespace: acme}
checks:
  - id: acme.cpu_online_floor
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

// runWithCheckFiles runs the CLI and returns the file check's verdict,
// evaluated or skipped, and the override audit it wrote.
func runWithCheckFiles(t *testing.T, args ...string) (health.CheckVerdict, string) {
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
	for _, v := range slices.Concat(verdict.CheckResults, verdict.SkippedChecks) {
		if v.CheckID == cpuFloorCheckID {
			return v, audit.String()
		}
	}
	t.Fatalf("%s verdict not found; stderr = %s", cpuFloorCheckID, stderr.String())
	return health.CheckVerdict{}, ""
}

func writeCheckFileConfig(t *testing.T, config string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "acme.yaml"), []byte(cpuFloorCheckFile), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("check_files: [acme.yaml]\n"+config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunLoadsChecksFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "acme.yaml")
	if err := os.WriteFile(path, []byte(cpuFloorCheckFile), 0o600); err != nil {
		t.Fatal(err)
	}

	v, _ := runWithCheckFiles(t, "--checks", path)
	if v.Severity != health.Warning || v.NVIDIAEndorsed {
		t.Errorf("severity = %v, endorsed = %v; want WARNING from a private check", v.Severity, v.NVIDIAEndorsed)
	}
}

// A config names check files relative to itself and overrides their
// thresholds like any other check's; the namespaced ID works as a config key
// and reaches the override audit whole.
func TestConfigCheckFilesAndOverrides(t *testing.T) {
	v, audit := runWithCheckFiles(t, "--config", writeCheckFileConfig(t, "checks:\n  acme.cpu_online_floor:\n    min_online_cpus: 1\n"))
	if v.Severity != health.Pass {
		t.Errorf("severity = %v, want PASS once the override lowers the floor", v.Severity)
	}
	if !strings.Contains(audit, "\nCHECK_ID="+cpuFloorCheckID+"\n") {
		t.Errorf("audit = %q, want CHECK_ID=%s", audit, cpuFloorCheckID)
	}
}

func TestConfigDisablesNamespacedCheck(t *testing.T) {
	v, _ := runWithCheckFiles(t, "--config", writeCheckFileConfig(t, "disabled_checks: [acme.cpu_online_floor]\n"))
	if v.SkipReason != health.CheckDisabled {
		t.Errorf("skip reason = %v, want CHECK_DISABLED", v.SkipReason)
	}
}

type nopWriteCloser struct{ bytes.Buffer }

func (*nopWriteCloser) Close() error { return nil }
