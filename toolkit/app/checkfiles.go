// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"os"
	"strings"

	"github.com/dsx-ai-factory/health-validation/catalog/checkfile"
)

// checkFilesFlag collects repeated --checks paths.
type checkFilesFlag []string

func (f *checkFilesFlag) String() string { return strings.Join(*f, ",") }

func (f *checkFilesFlag) Set(path string) error {
	*f = append(*f, path)
	return nil
}

const checkFilesUsage = "path to a YAML file of custom check definitions; repeat to load several (SPIKE)"

// loadCheckFiles parses each file and queues its definitions for
// registration beside [App.WithChecks] definitions, which is where
// duplicate IDs, CEL, and message placeholders are checked.
func (cfg *Config) loadCheckFiles(paths ...string) error {
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read check file: %w", err)
		}
		sets, err := checkfile.Parse(path, data)
		if err != nil {
			return fmt.Errorf("check file: %w", err)
		}
		for _, set := range sets {
			for _, d := range set.Checks {
				cfg.fileChecks = append(cfg.fileChecks, d.Check)
			}
		}
	}
	return nil
}
