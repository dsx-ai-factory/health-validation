// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// xidCatalogPath is a snapshot of the XIDs sheet of NVIDIA's Xid catalog,
// limited to the columns these tests read. Its header names the workbook it
// was copied from.
const xidCatalogPath = "testdata/xid_catalog.tsv"

var xidCatalogColumns = []string{"code", "mnemonic", "unused", "a100", "h_x00", "b_x00", "gb_x00", "rubin", "in_operation", "investigatory", "xid154_linkage"}

// catalogRow is one Xid code in the snapshot.
type catalogRow struct {
	mnemonic    string
	inOperation string
	code        int64
	applies     [5]bool // a100, h_x00, b_x00, gb_x00, rubin
	unused      bool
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
		row := catalogRow{code: code, mnemonic: fields[1], inOperation: fields[8]}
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
