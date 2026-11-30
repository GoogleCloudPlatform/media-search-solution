// Copyright 2025 Google, LLC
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
//
// Author: kingman (Charlie Wang)

package common

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const (
	FileCheckRetries = 2
	FileCheckDelay   = 2 * time.Second
	CommandSeparator = " "
)

type CommandStepConfig struct {
	BasicStepConfig
	CommandPath        string
	ArgsStringTemplate string
	CommandLogic       func(string) (string, error)
}

func NewCommandStepConfig(basicRunConfig *BasicRunConfig, stepKey, commandPath, argsStringTemplate string, commandLogic func(string) (string, error)) *CommandStepConfig {
	config := &CommandStepConfig{
		BasicStepConfig: BasicStepConfig{
			BasicRunConfig: basicRunConfig,
			StepKey:        stepKey,
		},
		CommandPath:        commandPath,
		ArgsStringTemplate: argsStringTemplate,
		CommandLogic:       commandLogic,
	}
	config.StepLogic = config.commandStepLogic
	return config
}

func (config *CommandStepConfig) commandStepLogic() (string, error) {
	inputFileFullPath, err := config.waitForInputFile()
	if err != nil {
		return "", err
	}
	return config.CommandLogic(inputFileFullPath)
}

// BuildCommandArgs converts an argument template into an argv slice that is
// safe to pass to exec.Command.
//
// The template is tokenized on CommandSeparator *before* any value is
// substituted, so every substituted value stays inside the single argv
// element of the token that referenced it. This prevents a value containing
// spaces (e.g. a user-controlled file name such as "a.mp4 -f ...") from being
// split into additional command-line options.
//
// Each "%s" placeholder is consumed positionally from values. An error is
// returned if the number of placeholders and values differ, or if any value
// contains control characters.
func BuildCommandArgs(template string, values ...string) ([]string, error) {
	for _, v := range values {
		if strings.ContainsFunc(v, unicode.IsControl) {
			return nil, fmt.Errorf("command argument contains control characters: %q", v)
		}
	}
	tokens := strings.Fields(template)
	args := make([]string, 0, len(tokens))
	next := 0
	for _, tok := range tokens {
		n := strings.Count(tok, "%s")
		if n == 0 {
			args = append(args, tok)
			continue
		}
		if next+n > len(values) {
			return nil, fmt.Errorf("argument template %q expects more values than the %d provided", template, len(values))
		}
		parts := make([]any, n)
		for i := range n {
			parts[i] = values[next+i]
		}
		next += n
		args = append(args, fmt.Sprintf(tok, parts...))
	}
	if next != len(values) {
		return nil, fmt.Errorf("argument template %q uses %d values but %d were provided", template, next, len(values))
	}
	return args, nil
}

// ValidateMediaPath ensures a path handed to ffmpeg/ffprobe is an absolute
// local file path. Absolute paths cannot be interpreted as command-line
// options (leading "-") or as ffmpeg protocol URLs (e.g. "concat:", "http:").
func ValidateMediaPath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("media path must be absolute: %q", path)
	}
	if strings.ContainsFunc(path, unicode.IsControl) {
		return fmt.Errorf("media path contains control characters: %q", path)
	}
	return nil
}

func (config *CommandStepConfig) waitForInputFile() (string, error) {
	inputFileFullPath := config.BasicRunConfig.MountPoint + "/" + config.BasicRunConfig.InputBucket + "/" + config.BasicRunConfig.InputFile
	for range FileCheckRetries {
		if _, err := os.Stat(inputFileFullPath); err == nil {
			return inputFileFullPath, nil
		}
		time.Sleep(FileCheckDelay)
	}
	return "", fmt.Errorf("input file %s not found after %d retries", inputFileFullPath, FileCheckRetries)

}
