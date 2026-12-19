// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// xidCatalogPath is a snapshot of the XIDs sheet of NVIDIA's Xid catalog,
// limited to the columns these tests read. Its header names the workbook it
// was copied from.
const xidCatalogPath = "testdata/xid_catalog.tsv"

var xidCatalogColumns = []string{"code", "mnemonic", "unused", "a100", "h_x00", "b_x00", "gb_x00", "rubin", "in_operation", "investigatory", "xid154_linkage"}

// familyArchitectures are the architectures each catalog family column
// covers, in column order.
var familyArchitectures = [5][]string{ampereArchitectures, hopperArchitectures, hgxBlackwellArchitectures, graceBlackwellArchitectures, rubinArchitectures}

// catalogRow is one Xid code in the snapshot.
type catalogRow struct {
	mnemonic    string
	inOperation string
	linkage     string
	code        int64
	applies     [5]bool // a100, h_x00, b_x00, gb_x00, rubin
	unused      bool
}

// architectures returns the architectures the catalog applies r to, in the
// order the checks list them.
func (r catalogRow) architectures() []string {
	var out []string
	for i, applies := range r.applies {
		if applies {
			out = append(out, familyArchitectures[i]...)
		}
	}
	return out
}

func loadXidCatalog(t *testing.T) []catalogRow {
	t.Helper()
	data, err := os.ReadFile(xidCatalogPath)
	if err != nil {
		t.Fatalf("read %s: %v", xidCatalogPath, err)
	}
	var rows []catalogRow
	sawColumns := false
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if !sawColumns {
			if !slices.Equal(fields, xidCatalogColumns) {
				t.Fatalf("%s:%d: columns %q, want %q", xidCatalogPath, i+1, fields, xidCatalogColumns)
			}
			sawColumns = true
			continue
		}
		if len(fields) != len(xidCatalogColumns) {
			t.Fatalf("%s:%d: %d fields, want %d", xidCatalogPath, i+1, len(fields), len(xidCatalogColumns))
		}
		for j, f := range fields {
			if f == "-" {
				fields[j] = ""
			}
		}
		code, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			t.Fatalf("%s:%d: code: %v", xidCatalogPath, i+1, err)
		}
		row := catalogRow{code: code, mnemonic: fields[1], inOperation: fields[8], linkage: fields[10]}
		flags := []*bool{&row.unused, &row.applies[0], &row.applies[1], &row.applies[2], &row.applies[3], &row.applies[4]}
		for j, flag := range flags {
			switch fields[2+j] {
			case "YES":
				*flag = true
			case "NO":
				*flag = false
			default:
				t.Fatalf("%s:%d: %s = %q, want YES or NO", xidCatalogPath, i+1, xidCatalogColumns[2+j], fields[2+j])
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// TestXidCatalog_Snapshot checks that the snapshot lists every catalog code
// once, in order, and names the workbook it was copied from.
func TestXidCatalog_Snapshot(t *testing.T) {
	rows := loadXidCatalog(t)
	if len(rows) != 184 {
		t.Fatalf("snapshot lists %d codes, want 184", len(rows))
	}
	for i, r := range rows {
		if r.code != int64(i+1) {
			t.Fatalf("row %d is Xid %d, want Xid %d", i+1, r.code, i+1)
		}
		if r.mnemonic == "" || r.inOperation == "" {
			t.Errorf("Xid %d: mnemonic %q, in-operation action %q; want both", r.code, r.mnemonic, r.inOperation)
		}
	}
	data, err := os.ReadFile(xidCatalogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^# sha256: [0-9a-f]{64}$`).Match(data) {
		t.Errorf("%s: no \"# sha256: \" line naming the workbook", xidCatalogPath)
	}
}

// disposition is how the checks answer one catalog code.
type disposition string

const (
	// dispositionChecked is a check built from criticalXids or
	// warningClasses, compared with rulebook.
	dispositionChecked disposition = "checked"
	// dispositionInformational is an IGNORE code that gpu_xid_informational
	// reports.
	dispositionInformational disposition = "informational"
	// dispositionUnexpected is an Unused code whose action is
	// UNEXPECTED_ERR_REPORT_ISSUE.
	dispositionUnexpected disposition = "unexpected"
	// dispositionHandWritten is one of handWrittenCodes.
	dispositionHandWritten disposition = "hand-written"
	// dispositionUnknown is a code only gpu_xid_unknown reports.
	dispositionUnknown disposition = "unknown"
)

// handWrittenCodes have checks built by their own functions, whose tests pin
// their rules: xid45Check, xid74Check, xid154Check, and nvlink5Check with the
// Xid 149 sub-code checks. The conformance test compares their architectures
// only. #467 compares the 144-150 decode table with the catalog.
var handWrittenCodes = []int64{45, 74, 144, 145, 146, 147, 148, 149, 150, 154}

// catalogVerdict is the severity and action a check gives one in-operation
// action.
type catalogVerdict struct {
	action   health.RecommendedAction
	severity health.Severity
}

func (v catalogVerdict) String() string {
	return fmt.Sprintf("%v %v %v", v.severity, v.action.OperationalState, v.action.RemediationActions)
}

// rulebook maps the catalog's in-operation actions to verdicts. A workflow
// maps to its solo branch, the action for the code seen alone.
var rulebook = map[string]catalogVerdict{
	"RESET_GPU":          {severity: health.Critical, action: resetAndService()},
	"CONTACT_SUPPORT":    {severity: health.Critical, action: health.Drain(health.RemediationActionServiceRequired)},
	"RETURN_TO_PROVIDER": {severity: health.Critical, action: health.Drain(health.RemediationActionServiceRequired)},
	"RESTART_VM":         {severity: health.Critical, action: health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired)},
	"RESTART_BM":         {severity: health.Critical, action: health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired)},
	"RESTART_APP":        {severity: health.Warning, action: health.MonitorWith(health.RemediationActionRestartApp)},
	"UPDATE_SWFW":        {severity: health.Warning, action: health.MonitorWith(health.RemediationActionUpdateSWFW)},
	// No check recommends reset_gpu_deferred yet (#464).
	"RESET_GPU_DEFERRED":          {severity: health.Warning, action: health.MonitorWith("reset_gpu_deferred")},
	"REPORT_ISSUE":                {severity: health.Warning, action: health.Monitor},
	"UNEXPECTED_ERR_REPORT_ISSUE": {severity: health.Warning, action: health.Monitor},
	"RECOVER_FEATURE_RESET_GPU":   {severity: health.Warning, action: health.Monitor},
	"WORKFLOW_XID_DBE":            {severity: health.Critical, action: resetAndService()},
	"WORKFLOW_XID_168":            {severity: health.Critical, action: health.Drain(health.RemediationActionServiceRequired)},
	"WORKFLOW_XID_171":            {severity: health.Critical, action: resetAndService()},
	"WORKFLOW_XID_172":            {severity: health.Warning, action: health.Monitor},
}

// Fields a difference from the catalog is keyed by, with its code.
const (
	fieldDisposition   = "disposition"
	fieldSeverity      = "severity"
	fieldAction        = "action"
	fieldArchitectures = "architectures"
	fieldLinkage       = "linkage"
	// fieldRules is an exception in a hand-written check's rules, which the
	// comparison does not read.
	fieldRules = "rules"
)

type deviationKey struct {
	field string
	code  int64
}

// deviation is a known difference from the catalog. issue is the #421
// sub-issue that removes it; 0 marks a permanent exception, which records in
// accepts the verdict its check must keep.
type deviation struct {
	accepts *catalogVerdict
	reason  string
	issue   int
}

// knownDeviations lists every difference between the checks and the catalog,
// keyed by code and field. TestXidCatalog_Conformance fails on a difference
// missing here and on an entry that no longer differs, so each change that
// closes a difference deletes its entry.
var knownDeviations = func() map[deviationKey]deviation {
	out := map[deviationKey]deviation{}
	add := func(field string, d deviation, codes ...int64) {
		for _, code := range codes {
			out[deviationKey{field: field, code: code}] = d
		}
	}
	add(fieldDisposition, deviation{issue: 463, reason: "the catalog gives it an action, but it has no check"},
		160, 161, 171, 173, 175, 179, 181, 183, 184)
	add(fieldDisposition, deviation{issue: 463, reason: "IGNORE, but missing from infoXids, so gpu_xid_unknown reports it"},
		174, 176)
	add(fieldDisposition, deviation{issue: 464, reason: "RESET_GPU_DEFERRED, still informational"}, 63)
	add(fieldSeverity, deviation{issue: 464, reason: "RESET_GPU_DEFERRED, still CRITICAL"}, 177)
	add(fieldAction, deviation{issue: 464, reason: "RESET_GPU_DEFERRED, still an immediate reset"}, 177)
	add(fieldDisposition, deviation{issue: 465, reason: "the catalog gives it an action, but it has no check"},
		163, 172, 178)
	add(fieldSeverity, deviation{issue: 465, reason: "UNEXPECTED_ERR_REPORT_ISSUE, still CRITICAL"}, 142)
	add(fieldAction, deviation{issue: 465, reason: "UNEXPECTED_ERR_REPORT_ISSUE, still service_required"}, 142)
	add(fieldDisposition, deviation{issue: 465, reason: "Unused with UNEXPECTED_ERR_REPORT_ISSUE, still informational"},
		1, 2, 3, 4, 5, 6, 7, 9, 10, 12, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 26, 27, 28, 29, 30,
		33, 34, 35, 36, 42, 47, 49, 50, 51, 52, 53, 55, 56, 57, 58, 59, 61, 65, 73, 81, 87, 90, 91,
		111, 112, 113, 114, 115, 116, 117, 118, 122, 123, 124, 125, 138)
	restartAndService := catalogVerdict{severity: health.Critical, action: health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired)}
	reset := catalogVerdict{severity: health.Critical, action: resetAndService()}
	add(fieldAction, deviation{accepts: &restartAndService, reason: "the XIDs sheet says CONTACT_SUPPORT and parsing-policy rule 46 a VM restart; restart_os then service_required covers both"}, 79)
	add(fieldAction, deviation{accepts: &reset, reason: "XID_154_EVAL; the reset follows parsing-policy rule 47, without the rule's Xid 154 override"}, 109)
	add(fieldAction, deviation{accepts: &reset, reason: "CHECK_UVM resets only if UVM or vGPU was in use, which the journal cannot show, so the check always resets (#138)"}, 159)
	add(fieldRules, deviation{reason: "on A100 any Xid 74 keeps the generic drain, because WORKFLOW_NVLINK_ERR documents Hopper registers only; TestXid74_ArchitectureAndThreshold pins it"}, 74)
	add(fieldLinkage, deviation{issue: 463, reason: "no node-level test of the code with a same-GPU Xid 154"}, 175, 179, 180)
	add(fieldLinkage, deviation{issue: 464, reason: "no node-level test of the code with a same-GPU Xid 154"}, 177)
	return out
}()

// differences maps each difference from the catalog to a description.
type differences map[deviationKey]string

func (d differences) add(code int64, field, format string, args ...any) {
	d[deviationKey{field: field, code: code}] = fmt.Sprintf(format, args...)
}

func expectedDisposition(r catalogRow) disposition {
	switch {
	case slices.Contains(handWrittenCodes, r.code):
		return dispositionHandWritten
	case r.inOperation == "IGNORE":
		return dispositionInformational
	case r.unused && r.inOperation == "UNEXPECTED_ERR_REPORT_ISSUE":
		return dispositionUnexpected
	}
	return dispositionChecked
}

func actualDisposition(code int64) disposition {
	switch {
	case builtinCovered()[code] && slices.Contains(handWrittenCodes, code):
		return dispositionHandWritten
	case builtinCovered()[code]:
		return dispositionChecked
	case isInformational(code):
		return dispositionInformational
	}
	return dispositionUnknown
}

func checkDefinitions() map[string]health.CheckDefinition {
	defs := make(map[string]health.CheckDefinition)
	for _, def := range Checks() {
		defs[def.ID] = def
	}
	return defs
}

// verdictOf returns the severity and action of a check with one rule; ok is
// false for a check with more.
func verdictOf(def health.CheckDefinition) (v catalogVerdict, ok bool) {
	if len(def.Rules) != 1 {
		return catalogVerdict{}, false
	}
	rule := def.Rules[0]
	v = catalogVerdict{severity: rule.Severity, action: def.RecommendedAction}
	if rule.HasRecommendedAction() {
		v.action = rule.RecommendedAction
	}
	return v, true
}

// catalogDifferences compares every catalog code with the checks.
func catalogDifferences(rows []catalogRow) differences {
	defs := checkDefinitions()
	diffs := differences{}
	listed := make(map[int64]bool)
	for _, r := range rows {
		listed[r.code] = true
		want, got := expectedDisposition(r), actualDisposition(r.code)
		if want != got {
			diffs.add(r.code, fieldDisposition, "the catalog's %s makes it %s, but it is %s", r.inOperation, want, got)
			continue
		}
		switch want {
		case dispositionChecked:
			def := defs[codeCheckID(r.code)]
			diffs.compareArchitectures(r, def)
			diffs.compareVerdict(r, def)
		case dispositionHandWritten:
			diffs.compareArchitectures(r, defs[codeCheckID(r.code)])
			for _, sub := range nvlink5SubXidCodes {
				if strings.HasPrefix(sub.subXidCode, strconv.FormatInt(r.code, 10)+".") {
					diffs.compareArchitectures(r, defs[subXidCodeCheckID(sub.subXidCode)])
				}
			}
		}
	}
	for code := range builtinCovered() {
		if !listed[code] {
			diffs.add(code, fieldDisposition, "it has a check, but the catalog does not list it")
		}
	}
	for code := range infoSet {
		if !listed[code] {
			diffs.add(code, fieldDisposition, "it is in infoXids, but the catalog does not list it")
		}
	}
	for _, code := range xid154FixtureCodes {
		if Xid154Fixtures[code] == nil {
			diffs.add(code, fieldLinkage, "#421 names it, but no node-level test pairs it with a same-GPU Xid 154")
		}
	}
	return diffs
}

func (d differences) compareArchitectures(r catalogRow, def health.CheckDefinition) {
	if want := r.architectures(); !slices.Equal(def.Architectures, want) {
		d.add(r.code, fieldArchitectures, "%s applies to %v, the catalog to %v", def.ID, def.Architectures, want)
	}
}

func (d differences) compareVerdict(r catalogRow, def health.CheckDefinition) {
	got, ok := verdictOf(def)
	if !ok {
		d.add(r.code, fieldDisposition, "%s has %d rules; list a check with more than one in handWrittenCodes", def.ID, len(def.Rules))
		return
	}
	want, ok := rulebook[r.inOperation]
	if !ok {
		d.add(r.code, fieldAction, "the rulebook has no entry for %s; %s recommends %v %v", r.inOperation, def.ID, got.action.OperationalState, got.action.RemediationActions)
		return
	}
	if got.severity != want.severity {
		d.add(r.code, fieldSeverity, "%s calls for %v, but %s is %v", r.inOperation, want.severity, def.ID, got.severity)
	}
	if !got.action.Equal(want.action) {
		d.add(r.code, fieldAction, "%s calls for %v %v, but %s recommends %v %v", r.inOperation,
			want.action.OperationalState, want.action.RemediationActions, def.ID, got.action.OperationalState, got.action.RemediationActions)
	}
}

func sortedKeys[V any](m map[deviationKey]V) []deviationKey {
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b deviationKey) int {
		return cmp.Or(cmp.Compare(a.code, b.code), strings.Compare(a.field, b.field))
	})
	return keys
}

// TestXidCatalog_Conformance gives each catalog code a disposition and
// compares checked codes with rulebook. Every difference must be in
// knownDeviations, every entry there must still differ, and a permanent
// exception's check must keep the verdict the entry accepts.
func TestXidCatalog_Conformance(t *testing.T) {
	diffs := catalogDifferences(loadXidCatalog(t))
	for _, key := range sortedKeys(diffs) {
		if _, ok := knownDeviations[key]; !ok {
			t.Errorf("Xid %d %s: %s. Fix it or add it to knownDeviations.", key.code, key.field, diffs[key])
		}
	}
	defs := checkDefinitions()
	for _, key := range sortedKeys(knownDeviations) {
		d := knownDeviations[key]
		switch {
		case key.field == fieldRules:
			if d.issue != 0 || !slices.Contains(handWrittenCodes, key.code) {
				t.Errorf("knownDeviations: Xid %d rules must be a permanent exception on a hand-written check", key.code)
			}
			continue
		case d.accepts != nil:
			if got, _ := verdictOf(defs[codeCheckID(key.code)]); got.severity != d.accepts.severity || !got.action.Equal(d.accepts.action) {
				t.Errorf("knownDeviations: Xid %d %s accepts %v, but %s gives %v", key.code, key.field, *d.accepts, codeCheckID(key.code), got)
			}
		case d.issue == 0:
			t.Errorf("knownDeviations: Xid %d %s is a permanent exception, so it must record the verdict it accepts", key.code, key.field)
		}
		if _, ok := diffs[key]; !ok {
			t.Errorf("knownDeviations: Xid %d %s (%s) no longer differs from the catalog; delete the entry", key.code, key.field, d.reason)
		}
	}
}

// linkage is what the catalog's "Xid 154 linkage" column says about a code.
type linkage int

const (
	linkageNone linkage = iota
	// linkageLinked is "yes", or the driver release from which the code
	// triggers an Xid 154.
	linkageLinked
	linkageConditional
)

func (l linkage) String() string {
	return [...]string{"none", "linked", "conditional"}[l]
}

var linkageSinceDriverRE = regexp.MustCompile(`^CUDA \d+(\.\d+)*; GPU driver R\d+$`)

// parseLinkage reads one linkage cell. ok is false for wording it does not
// know, so a new wording needs a decision.
func parseLinkage(cell string) (l linkage, ok bool) {
	switch {
	case cell == "", strings.EqualFold(cell, "no"):
		return linkageNone, true
	case cell == "yes", strings.HasPrefix(cell, "yes; "), linkageSinceDriverRE.MatchString(cell):
		return linkageLinked, true
	case cell == "Observed; conditional":
		return linkageConditional, true
	}
	return linkageNone, false
}

// xid154LinkedCodes are the codes the catalog expects to trigger an Xid 154.
// Each keeps its own check's verdict: no check ties a logged Xid 154 to the
// fault it answers. The parsing-policy proposal (#468) covers that.
var xid154LinkedCodes = []int64{
	48, 62, 63, 64, 74, 79, 94, 95, 109, 110, 119, 120, 136, 140, 143, 144, 145, 146, 147, 148,
	149, 150, 155, 156, 158, 159, 160, 161, 175, 177, 179, 180,
}

// xid154ConditionalCodes are marked "Observed; conditional".
var xid154ConditionalCodes = []int64{184}

// xid154FixtureCodes are the linked codes #421 names. Each needs a
// node-level test of the code with a same-GPU Xid 154, registered in
// Xid154Fixtures.
var xid154FixtureCodes = []int64{175, 177, 179, 180}

func TestParseLinkage(t *testing.T) {
	tests := []struct {
		cell   string
		want   linkage
		wantOK bool
	}{
		{"", linkageNone, true},
		{"no", linkageNone, true},
		{"No", linkageNone, true},
		{"yes", linkageLinked, true},
		{"yes; support with Xid introduction", linkageLinked, true},
		{"CUDA 12.7; GPU driver R565", linkageLinked, true},
		{"CUDA 12.9; GPU driver R575", linkageLinked, true},
		{"Observed; conditional", linkageConditional, true},
		{"CUDA 12.7", linkageNone, false},
		{"maybe", linkageNone, false},
	}
	for _, tt := range tests {
		got, ok := parseLinkage(tt.cell)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("parseLinkage(%q) = (%v, %v), want (%v, %v)", tt.cell, got, ok, tt.want, tt.wantOK)
		}
	}
}

// TestXidCatalog_Xid154Linkage checks that xid154LinkedCodes and
// xid154ConditionalCodes are exactly the codes the snapshot marks, and runs
// the node-level tests registered in Xid154Fixtures.
func TestXidCatalog_Xid154Linkage(t *testing.T) {
	for _, r := range loadXidCatalog(t) {
		got, ok := parseLinkage(r.linkage)
		if !ok {
			t.Errorf("Xid %d: Xid 154 linkage %q has unknown wording", r.code, r.linkage)
			continue
		}
		want := linkageNone
		switch {
		case slices.Contains(xid154LinkedCodes, r.code):
			want = linkageLinked
		case slices.Contains(xid154ConditionalCodes, r.code):
			want = linkageConditional
		}
		if got != want {
			t.Errorf("Xid %d: the catalog's Xid 154 linkage %q reads %v, recorded %v", r.code, r.linkage, got, want)
		}
	}
	for _, code := range xid154FixtureCodes {
		if !slices.Contains(xid154LinkedCodes, code) {
			t.Errorf("Xid %d needs a linkage fixture but is not in xid154LinkedCodes", code)
		}
	}
	for _, code := range slices.Sorted(maps.Keys(Xid154Fixtures)) {
		t.Run(fmt.Sprintf("Xid %d with Xid 154", code), Xid154Fixtures[code])
	}
}
