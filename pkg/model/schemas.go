// Copyright 2025 Google, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// Author: rrmcguinness (Ryan McGuinness)
//         jaycherian (Jay Cherian)
//         kingman (Charlie Wang)

package model

import "google.golang.org/genai"

func NewMediaSummarySchema() *genai.Schema {
	// Define the schema for MediaSummary
	return &genai.Schema{
		Type: "object",
		Properties: map[string]*genai.Schema{
			"title":             {Type: "string"},
			"category":          {Type: "string"},
			"summary":           {Type: "string"},
			"length_in_seconds": {Type: "integer"},
			"media_url":         {Type: "string", Nullable: genai.Ptr(true)},
			"director":          {Type: "string", Nullable: genai.Ptr(true)},
			"release_year":      {Type: "integer", Nullable: genai.Ptr(true)},
			"genre":             {Type: "string", Nullable: genai.Ptr(true)},
			"rating":            {Type: "string", Nullable: genai.Ptr(true)},
			"cast": {
				Type:     "array",
				Nullable: genai.Ptr(true),
				Items: &genai.Schema{
					Type: "object",
					Properties: map[string]*genai.Schema{
						"character_name": {Type: "string"},
						"actor_name":     {Type: "string"},
					},
					Required: []string{"character_name", "actor_name"},
				},
			},
			"segment_time_stamps": {
				Type:     "array",
				Nullable: genai.Ptr(true),
				Items: &genai.Schema{
					Type: "object",
					Properties: map[string]*genai.Schema{
						"start": {Type: "string"},
						"end":   {Type: "string"},
					},
					Required: []string{"start", "end"},
				},
			},
		},
		Required: []string{"title", "category", "summary", "length_in_seconds"},
	}
}

func NewSegmentExtractorSchema() *genai.Schema {
	// Define the schema for SegmentExtractor
	return &genai.Schema{
		Type: "object",
		Properties: map[string]*genai.Schema{
			"sequence": {Type: "integer"},
			"start":    {Type: "string"},
			"end":      {Type: "string"},
			"script":   {Type: "string"},
		},
		Required: []string{"sequence", "start", "end", "script"},
	}
}

func newShotDescriptionItemSchema() *genai.Schema {
	return &genai.Schema{
		Type: "object",
		Properties: map[string]*genai.Schema{
			"index":       {Type: "integer"},
			"description": {Type: "string"},
			"shot_size": {
				Type:     "string",
				Nullable: genai.Ptr(true),
				Enum:     ShotSizeValues(),
			},
			"camera_angle": {
				Type:     "string",
				Nullable: genai.Ptr(true),
				Enum:     CameraAngleValues(),
			},
			"camera_movement": {
				Type:     "string",
				Nullable: genai.Ptr(true),
				Enum:     CameraMovementValues(),
			},
			"on_screen_text":        {Type: "string"},
			"people":                {Type: "array", Items: &genai.Schema{Type: "string"}},
			"inferred_names":        {Type: "array", Items: &genai.Schema{Type: "string"}},
			"same_shot_as_previous": {Type: "boolean"},
			"needs_closer_look":     {Type: "boolean"},
			"missed_transitions": {
				Type: "array",
				Items: &genai.Schema{
					Type: "object",
					Properties: map[string]*genai.Schema{
						"offset_s": {Type: "number"},
						"type": {
							Type: "string",
							Enum: []string{"CUT", "DISSOLVE", "FADE", "WIPE", "OTHER"},
						},
						"note": {Type: "string", Nullable: genai.Ptr(true)},
					},
					Required: []string{"offset_s", "type"},
				},
			},
		},
		Required: []string{
			"index",
			"description",
			"shot_size",
			"camera_angle",
			"camera_movement",
			"on_screen_text",
			"people",
			"inferred_names",
			"same_shot_as_previous",
			"missed_transitions",
		},
	}
}

// NewSegmentExtractorWithShotsSchema extends the segment extractor response
// schema with per-shot descriptions and nullable MovieLabs Creative Vocabulary
// shot-grammar enums (null when no allowed term fits).
func NewSegmentExtractorWithShotsSchema() *genai.Schema {
	return &genai.Schema{
		Type: "object",
		Properties: map[string]*genai.Schema{
			"sequence": {Type: "integer"},
			"start":    {Type: "string"},
			"end":      {Type: "string"},
			"script":   {Type: "string"},
			"shots": {
				Type:  "array",
				Items: newShotDescriptionItemSchema(),
			},
		},
		Required: []string{"sequence", "start", "end", "script", "shots"},
	}
}

// NewShotDescriptionsChunkSchema returns the response schema for a chunked
// frame-anchored shot-description request, containing only `shots` without
// segment-level fields.
func NewShotDescriptionsChunkSchema() *genai.Schema {
	return &genai.Schema{
		Type: "object",
		Properties: map[string]*genai.Schema{
			"shots": {
				Type:  "array",
				Items: newShotDescriptionItemSchema(),
			},
		},
		Required: []string{"shots"},
	}
}

// NewSingleShotDescriptionSchema returns the response schema for a single
// escalated shot description object.
func NewSingleShotDescriptionSchema() *genai.Schema {
	return newShotDescriptionItemSchema()
}
