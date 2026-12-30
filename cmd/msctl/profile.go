// Copyright 2026 Google, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/profiles"
)

func runProfileCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printRootUsage(stderr)
		return errors.New("missing profile subcommand (expected lint)")
	}
	switch args[0] {
	case "lint":
		return runProfileLintCmd(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return nil
	default:
		return fmt.Errorf("unknown profile subcommand %q (expected lint)", args[0])
	}
}

func runProfileLintCmd(args []string, stdout, stderr io.Writer) error {
	var (
		profilesPath string
		catalogPath  string
		includeTier2 bool
	)
	fs := flag.NewFlagSet("profile lint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&profilesPath, "profiles", "configs/ontologies/profiles.toml", "path to ontology profiles TOML")
	fs.StringVar(&catalogPath, "catalog", "configs/ontologies/catalog.toml", "path to ontology catalog TOML")
	fs.BoolVar(&includeTier2, "include-tier2", false, "allow profiles referencing Tier 2 (restricted) schemes")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cat, err := ontology.LoadCatalog(catalogPath)
	if err != nil {
		return err
	}
	pf, err := profiles.Load(profilesPath)
	if err != nil {
		return err
	}

	resolvedList, warnings, errs := profiles.LintAndResolve(pf, cat, profiles.LintOptions{
		IncludeTier2: includeTier2,
		CatalogDir:   filepath.Dir(catalogPath),
	})
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	for _, resolved := range resolvedList {
		header := resolved.ID
		if resolved.Version != "" {
			header += "@" + resolved.Version
		}
		unit := ""
		if resolved.SegmentationUnit != "" {
			unit = fmt.Sprintf(", unit=%s", resolved.SegmentationUnit)
		}
		fmt.Fprintf(stdout, "PROFILE %s (chain=%s%s, axes=%d)\n",
			header, strings.Join(resolved.Chain, " -> "), unit, len(resolved.Axes))
		for _, a := range resolved.Axes {
			rootPart := ""
			if a.Root != "" {
				rootPart = fmt.Sprintf(", root=%s", a.Root)
			}
			extra := ""
			if a.Method == profiles.MethodRetrieveVerify {
				extra = fmt.Sprintf(", top_k=%d", a.TopK)
			}
			fmt.Fprintf(stdout, "  - %s: %s@%s [%s, %s%s%s, max_picks=%d, min_confidence=%.2f]\n",
				a.Axis, a.Scheme, a.SchemeVersion, a.Level, a.Method, rootPart, extra, a.MaxPicks, a.EffectiveMinConfidence())
		}
	}
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARN: %s\n", w)
	}
	fmt.Fprintf(stdout, "OK: linted %d profile(s)\n", len(resolvedList))
	return nil
}
