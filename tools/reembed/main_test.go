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
//
// Author: kingman (Charlie Wang)

package main

import (
	"context"
	"reflect"
	"testing"

	"google.golang.org/genai"
)

func TestEmbeddingValues(t *testing.T) {
	resp := func(values ...float32) *genai.EmbedContentResponse {
		return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: values}}}
	}
	tests := []struct {
		name    string
		resp    *genai.EmbedContentResponse
		dims    int
		want    []float64
		wantErr bool
	}{
		{name: "matching_dims", resp: resp(0.5, -1, 2), dims: 3, want: []float64{0.5, -1, 2}},
		{name: "model_default_dims", resp: resp(1, 2), dims: 0, want: []float64{1, 2}},
		{name: "dimension_mismatch", resp: resp(1, 2), dims: 768, wantErr: true},
		{name: "no_embeddings", resp: &genai.EmbedContentResponse{}, dims: 3, wantErr: true},
		{name: "nil_response", resp: nil, dims: 3, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := embeddingValues(tc.resp, tc.dims)
			if (err != nil) != tc.wantErr {
				t.Fatalf("embeddingValues(%v, %d) error = %v, wantErr %v", tc.resp, tc.dims, err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("embeddingValues(%v, %d) = %v, want %v", tc.resp, tc.dims, got, tc.want)
			}
		})
	}
}

func TestRunValidatesFlags(t *testing.T) {
	tests := []struct {
		name string
		opts options
	}{
		{name: "missing_project", opts: options{rpm: 100}},
		{name: "non_positive_rpm", opts: options{project: "p", rpm: 0}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := run(context.Background(), tc.opts); err == nil {
				t.Errorf("run(%+v) = nil, want error", tc.opts)
			}
		})
	}
}
