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
// Author: rrmcguinness (Ryan McGuinness)
//         kingman (Charlie Wang)

package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	common "github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
)

const (
	// DefaultArgsStringTemplate encodes the proxy. The width is capped at the
	// target width but never upscaled (Gemini tokenizes video per frame, so a
	// larger proxy adds no detail, only bytes), and kept even for H.264; the
	// height follows the aspect ratio (-2: even). Audio with more than two
	// channels (such as 5.1) is downmixed to stereo at 128 kb/s with an explicit
	// stereo channel layout so multi-channel sources don't bloat the proxy or
	// rely on guessed layouts, while mono and stereo inputs keep their channel
	// layout; ffmpeg ignores these audio flags on video-only inputs. +faststart
	// writes the MP4 index (moov) at the front, so readers of the proxy (Gemini
	// requests with time offsets, ffmpeg/ffprobe over the GCS mount) don't have
	// to fetch it from the end of the file. When KEYFRAME_INTERVAL_SEC is > 0,
	// buildProxyArgs also inserts -force_key_frames expr:gte(t,n_forced*<N>) so
	// stream-copy segment clips can start close to any boundary without
	// re-encoding, while keeping libx264's automatic scenecut keyframes.
	DefaultArgsStringTemplate  = "-analyzeduration 0 -probesize 5000000 -y -hide_banner -i %s -filter:v scale=w=trunc(min(iw\\,%s)/2)*2:h=-2 -filter:a aformat=channel_layouts=stereo|mono -b:a 128k -movflags +faststart -f mp4 %s"
	DefaultKeyframeIntervalSec = "1"
	TempFilePrefix             = "ffmpeg-output-"
)

type ProxyCommandConfig struct {
	common.CommandStepConfig
	OutputFolder        string
	TargetWidth         string
	OutputFormat        string
	KeyframeIntervalSec string
}

func NewProxyCommandConfig(basicRunConfig *common.BasicRunConfig, stepKey, commandPath, argsStringTemplate, outputFolder, targetWidth, outputFormat, keyframeIntervalSec string) *ProxyCommandConfig {
	commandStepConfig := common.NewCommandStepConfig(basicRunConfig, stepKey, commandPath, argsStringTemplate, nil)
	config := &ProxyCommandConfig{
		CommandStepConfig:   *commandStepConfig,
		OutputFolder:        outputFolder,
		TargetWidth:         targetWidth,
		OutputFormat:        outputFormat,
		KeyframeIntervalSec: keyframeIntervalSec,
	}
	commandStepConfig.CommandLogic = config.proxyStepLogic
	return config
}

// buildProxyArgs validates numeric proxy flags and expands the ffmpeg template
// via common.BuildCommandArgs. A positive keyframeIntervalSec inserts
// -force_key_frames expr:gte(t,n_forced*<N>) (no spaces or outer quotes, since
// exec.Command invokes ffmpeg directly without a shell); 0 disables forced
// keyframes.
func buildProxyArgs(template, inputPath, targetWidth, keyframeIntervalSec, outputPath string) ([]string, error) {
	if _, err := strconv.Atoi(targetWidth); err != nil {
		return nil, fmt.Errorf("OUTPUT_WIDTH must be an integer, got %q", targetWidth)
	}
	interval, err := strconv.Atoi(keyframeIntervalSec)
	if err != nil || interval < 0 {
		return nil, fmt.Errorf("KEYFRAME_INTERVAL_SEC must be a non-negative integer, got %q", keyframeIntervalSec)
	}
	args, err := common.BuildCommandArgs(template, inputPath, targetWidth, outputPath)
	if err != nil {
		return nil, err
	}
	if interval > 0 {
		idx := max(len(args)-1, 0)
		args = slices.Insert(args, idx, "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", interval))
	}
	return args, nil
}

func (config *ProxyCommandConfig) proxyStepLogic(inputFileFullPath string) (string, error) {
	if err := common.ValidateMediaPath(inputFileFullPath); err != nil {
		log.Fatalf("invalid input file: %v", err)
	}
	file, err := os.Open(inputFileFullPath)
	if err != nil {
		log.Fatalf("error opening input file %s: %v", inputFileFullPath, err)
	}
	defer file.Close()
	tempFile, err := os.CreateTemp("", TempFilePrefix)
	if err != nil {
		log.Fatalf("error creating temp file: %v", err)
	}
	tempFile.Close()

	args, err := buildProxyArgs(config.ArgsStringTemplate, file.Name(), config.TargetWidth, config.KeyframeIntervalSec, tempFile.Name())
	if err != nil {
		log.Fatalf("error building ffmpeg arguments: %v", err)
	}
	cmd := exec.Command(config.CommandPath, args...)
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		log.Fatalf("error running ffmpeg command: %v", err)
	}

	outputName := config.BasicRunConfig.InputFile
	if ext := filepath.Ext(config.BasicRunConfig.InputFile); ext != config.OutputFormat {
		outputName = strings.TrimSuffix(outputName, ext) + config.OutputFormat
	}

	outputFile := fmt.Sprintf("%s/%s/%s", config.BasicRunConfig.MountPoint, config.OutputFolder, outputName)

	err = MoveFile(tempFile.Name(), outputFile)
	if err != nil {
		log.Fatalf("error moving file: %v", err)
	}

	return fmt.Sprintf("%s/%s", config.OutputFolder, outputName), nil
}

func main() {
	commandPath := common.Getenv("COMMAND_PATH", "bin/ffmpeg")
	outputFormat := common.Getenv("OUTPUT_FORMAT", ".mp4")
	targetWidth := common.Getenv("OUTPUT_WIDTH", "740")
	keyframeIntervalSec := common.Getenv("KEYFRAME_INTERVAL_SEC", DefaultKeyframeIntervalSec)
	outputFolder := os.Getenv("OUTPUT_FOLDER")
	if len(outputFolder) == 0 {
		log.Fatal("OUTPUT_FOLDER not specified")
	}
	basicRunConfig, err := common.NewBasicRunConfig()
	if err != nil {
		log.Fatal(err)
	}
	config := NewProxyCommandConfig(basicRunConfig, common.GENERATE_PROXY_STEP, commandPath, DefaultArgsStringTemplate, outputFolder, targetWidth, outputFormat, keyframeIntervalSec)

	config.RunStep()
}

func MoveFile(sourcePath, destPath string) error {
	inputFile, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("could not open source file: %v", err)
	}
	defer inputFile.Close()

	outputFile, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("could not open dest file: %v", err)
	}
	defer outputFile.Close()

	_, err = io.Copy(outputFile, inputFile)
	if err != nil {
		return fmt.Errorf("could not copy to dest from source: %v", err)
	}

	inputFile.Close()

	err = os.Remove(sourcePath)
	if err != nil {
		return fmt.Errorf("could not remove source file: %v", err)
	}
	return nil
}
