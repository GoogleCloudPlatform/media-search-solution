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

// Command msctl manages ontology vocabularies and grounding profiles for
// media-search-solution.
//
//	go run ./cmd/msctl ontology validate -scheme=all
//	go run ./cmd/msctl ontology load -scheme=km_trailer -project=my-project -dry-run
//	go run ./cmd/msctl profile lint
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr, defaultDeps()); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer, deps cliDeps) error {
	if len(args) == 0 {
		printRootUsage(stderr)
		return fmt.Errorf("missing command")
	}
	switch args[0] {
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return nil
	case "ontology":
		return runOntologyCommand(ctx, args[1:], stdout, stderr, deps)
	case "profile":
		return runProfileCommand(args[1:], stdout, stderr)
	default:
		printRootUsage(stderr)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func printRootUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: msctl <command> [args]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  ontology load      Load, validate, optionally embed, and insert ontology schemes into BigQuery.")
	fmt.Fprintln(w, "  ontology validate  Parse and validate ontology schemes locally without contacting Google Cloud.")
	fmt.Fprintln(w, "  profile lint       Resolve and validate ontology grounding profiles against the catalog.")
}
