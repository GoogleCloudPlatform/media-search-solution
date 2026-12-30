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

package cloud

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestSegmentationSnapInsideSpeech(t *testing.T) {
	t.Run("omitted leaves pointer nil", func(t *testing.T) {
		var cfg Config
		if _, err := toml.Decode("[segmentation]\nsnap_transitions = true\n", &cfg); err != nil {
			t.Fatal(err)
		}
		if !cfg.Segmentation.SnapTransitions {
			t.Error("SnapTransitions = false, want true")
		}
		if cfg.Segmentation.SnapInsideSpeech != nil {
			t.Errorf("SnapInsideSpeech = %v, want nil when omitted", *cfg.Segmentation.SnapInsideSpeech)
		}
	})

	t.Run("explicit false", func(t *testing.T) {
		var cfg Config
		if _, err := toml.Decode("[segmentation]\nsnap_inside_speech = false\n", &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Segmentation.SnapInsideSpeech == nil || *cfg.Segmentation.SnapInsideSpeech {
			t.Errorf("SnapInsideSpeech = %v, want pointer to false", cfg.Segmentation.SnapInsideSpeech)
		}
	})

	t.Run("two-file overlay overrides true to false", func(t *testing.T) {
		var cfg Config
		if _, err := toml.Decode("[segmentation]\nsnap_inside_speech = true\n", &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Segmentation.SnapInsideSpeech == nil || !*cfg.Segmentation.SnapInsideSpeech {
			t.Fatalf("after base: SnapInsideSpeech = %v, want true", cfg.Segmentation.SnapInsideSpeech)
		}
		if _, err := toml.Decode("[segmentation]\nsnap_inside_speech = false\n", &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Segmentation.SnapInsideSpeech == nil || *cfg.Segmentation.SnapInsideSpeech {
			t.Errorf("after overlay: SnapInsideSpeech = %v, want false", cfg.Segmentation.SnapInsideSpeech)
		}
	})

	t.Run("LoadConfig overlay overrides true to false", func(t *testing.T) {
		dir := t.TempDir()
		base := "[segmentation]\nsnap_transitions = true\nsnap_inside_speech = true\ntransition_snap_window_ms = 5000\n"
		env := "[segmentation]\nsnap_inside_speech = false\n"
		if err := os.WriteFile(filepath.Join(dir, ".env.toml"), []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".env.prod.toml"), []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvConfigFilePrefix, dir)
		t.Setenv(EnvConfigRuntime, "prod")
		cfg := NewConfig()
		LoadConfig(cfg)
		if !cfg.Segmentation.SnapTransitions || cfg.Segmentation.TransitionSnapWindowMs != 5000 {
			t.Errorf("base fields lost: %+v", cfg.Segmentation)
		}
		if cfg.Segmentation.SnapInsideSpeech == nil || *cfg.Segmentation.SnapInsideSpeech {
			t.Errorf("SnapInsideSpeech = %v, want false after LoadConfig overlay", cfg.Segmentation.SnapInsideSpeech)
		}
	})

	t.Run("all transition snapping fields decode from TOML", func(t *testing.T) {
		raw := `[segmentation]
snap_transitions = true
transition_snap_window_ms = 4500
snap_inside_speech = true
soft_cut_threshold = 0
fade_min_ms = 250
dissolve_residual_max = 0.22
dissolve_across_min = 18.5
`
		cfg := NewConfig()
		if _, err := toml.Decode(raw, cfg); err != nil {
			t.Fatal(err)
		}
		s := cfg.Segmentation
		if !s.SnapTransitions || s.TransitionSnapWindowMs != 4500 || s.SnapInsideSpeech == nil || !*s.SnapInsideSpeech ||
			s.SoftCutThreshold != 0 || s.FadeMinMs != 250 || s.DissolveResidualMax != 0.22 || s.DissolveAcrossMin != 18.5 {
			t.Errorf("decoded Segmentation = %+v", s)
		}
		if !cfg.Shots.MotionGuard {
			t.Error("NewConfig().Shots.MotionGuard = false, want true")
		}
	})
}

func TestSegmentationClipSegments(t *testing.T) {
	on, off := true, false
	tests := []struct {
		name  string
		files []string // decoded in order, like LoadConfig's base and environment files
		want  *bool
	}{
		{"omitted", []string{"[segmentation]\nmode = \"windowed\"\n"}, nil},
		{"false", []string{"[segmentation]\nclip_segments = false\n"}, &off},
		{"environment file without the key keeps the base value", []string{"[segmentation]\nclip_segments = true\n", "[segmentation]\nmode = \"windowed\"\n"}, &on},
		{"environment file turns it off", []string{"[segmentation]\nclip_segments = true\n", "[segmentation]\nclip_segments = false\n"}, &off},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := NewConfig()
			for _, f := range tc.files {
				if _, err := toml.Decode(f, cfg); err != nil {
					t.Fatalf("toml.Decode(%q) error: %v", f, err)
				}
			}
			got := cfg.Segmentation.ClipSegments
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("Segmentation.ClipSegments after %q = %v, want %v", tc.files, deref(got), deref(tc.want))
			}
		})
	}
}

func deref(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}

func TestShotsDescribe(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  bool
	}{
		{"omitted defaults to false", []string{"[shots]\nenabled = true\n"}, false},
		{"explicit true", []string{"[shots]\nenabled = true\ndescribe = true\n"}, true},
		{"overlay turns it off", []string{"[shots]\ndescribe = true\n", "[shots]\ndescribe = false\n"}, false},
		{"overlay without key keeps base value", []string{"[shots]\ndescribe = true\n", "[shots]\nenabled = true\n"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := NewConfig()
			for _, f := range tc.files {
				if _, err := toml.Decode(f, cfg); err != nil {
					t.Fatalf("toml.Decode(%q) error: %v", f, err)
				}
			}
			if cfg.Shots.Describe != tc.want {
				t.Errorf("Shots.Describe = %v, want %v", cfg.Shots.Describe, tc.want)
			}
		})
	}
}

func TestShotsDescribeOptions(t *testing.T) {
	t.Run("omitted leaves zero values", func(t *testing.T) {
		cfg := NewConfig()
		if _, err := toml.Decode("[shots]\nenabled = true\ndescribe = true\n", cfg); err != nil {
			t.Fatal(err)
		}
		s := cfg.Shots
		if s.DescribeMode != "" || s.DescribeFrames != "" || s.DescribeChunkSize != 0 ||
			s.DescribeMaxFrames != 0 || s.DescribeMediaResolution != "" ||
			s.DescribeThinkingLevel != "" || s.ExposeInferredNames {
			t.Errorf("unexpected non-zero defaults: %+v", s)
		}
	})

	t.Run("repo env.toml defaults", func(t *testing.T) {
		cfg := NewConfig()
		if _, err := toml.DecodeFile(filepath.Join("..", "..", "configs", ".env.toml"), cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Shots.DescribeMediaResolution != "low" || cfg.Shots.DescribeThinkingLevel != "low" || cfg.Shots.ExposeInferredNames {
			t.Errorf("repo defaults = (media_resolution=%q, thinking_level=%q, expose_inferred_names=%v), want (low, low, false)",
				cfg.Shots.DescribeMediaResolution, cfg.Shots.DescribeThinkingLevel, cfg.Shots.ExposeInferredNames)
		}
	})

	t.Run("explicit values and overlay", func(t *testing.T) {
		cfg := NewConfig()
		base := `
[shots]
describe_mode = "frames"
describe_frames = "adaptive"
describe_chunk_size = 10
describe_max_frames = 6
describe_media_resolution = "low"
describe_thinking_level = "low"
expose_inferred_names = false
`
		overlay := `
[shots]
describe_mode = "video"
describe_frames = "tri"
describe_chunk_size = 8
describe_max_frames = 4
describe_media_resolution = "high"
describe_thinking_level = "default"
expose_inferred_names = true
`
		if _, err := toml.Decode(base, cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Shots.DescribeMode != "frames" || cfg.Shots.DescribeFrames != "adaptive" ||
			cfg.Shots.DescribeChunkSize != 10 || cfg.Shots.DescribeMaxFrames != 6 ||
			cfg.Shots.DescribeMediaResolution != "low" || cfg.Shots.DescribeThinkingLevel != "low" ||
			cfg.Shots.ExposeInferredNames {
			t.Fatalf("base mismatch: %+v", cfg.Shots)
		}
		if _, err := toml.Decode(overlay, cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Shots.DescribeMode != "video" || cfg.Shots.DescribeFrames != "tri" ||
			cfg.Shots.DescribeChunkSize != 8 || cfg.Shots.DescribeMaxFrames != 4 ||
			cfg.Shots.DescribeMediaResolution != "high" || cfg.Shots.DescribeThinkingLevel != "default" ||
			!cfg.Shots.ExposeInferredNames {
			t.Errorf("overlay mismatch: %+v", cfg.Shots)
		}
	})
}

func TestShotsEmbedConfig(t *testing.T) {
	t.Run("omitted uses Go zero defaults", func(t *testing.T) {
		cfg := NewConfig()
		if _, err := toml.Decode("[shots]\nenabled = true\n", cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Shots.Embed {
			t.Error("Shots.Embed = true, want false when omitted")
		}
		if cfg.Shots.VisualEmbedding != "" {
			t.Errorf("Shots.VisualEmbedding = %q, want empty when omitted", cfg.Shots.VisualEmbedding)
		}
		if cfg.Shots.EmbedConcurrency != 0 {
			t.Errorf("Shots.EmbedConcurrency = %d, want 0 when omitted", cfg.Shots.EmbedConcurrency)
		}
		if cfg.BigQueryDataSource.ShotEmbeddingTable != "" {
			t.Errorf("ShotEmbeddingTable = %q, want empty when omitted", cfg.BigQueryDataSource.ShotEmbeddingTable)
		}
	})

	t.Run("repo env.toml defaults", func(t *testing.T) {
		cfg := NewConfig()
		if _, err := toml.DecodeFile(filepath.Join("..", "..", "configs", ".env.toml"), cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.BigQueryDataSource.ShotEmbeddingTable != "shot_embeddings" ||
			!cfg.Shots.Embed || cfg.Shots.VisualEmbedding != "frames" || cfg.Shots.EmbedConcurrency != 8 ||
			cfg.EmbeddingModels["multi-lingual"].MaxRequestsPerMinute != 300 ||
			cfg.EmbeddingModels["en-us"].MaxRequestsPerMinute != 300 {
			t.Errorf("repo defaults mismatch: table=%q shots=%+v multiRPM=%d enRPM=%d",
				cfg.BigQueryDataSource.ShotEmbeddingTable, cfg.Shots,
				cfg.EmbeddingModels["multi-lingual"].MaxRequestsPerMinute,
				cfg.EmbeddingModels["en-us"].MaxRequestsPerMinute)
		}
	})

	t.Run("explicit values and overlay override", func(t *testing.T) {
		cfg := NewConfig()
		base := `
[big_query_data_source]
shot_embedding_table = "shot_embeddings"
[shots]
embed = true
visual_embedding = "frames"
embed_concurrency = 8
`
		overlay := `
[shots]
visual_embedding = "none"
embed_concurrency = 4
`
		for _, src := range []string{base, overlay} {
			if _, err := toml.Decode(src, cfg); err != nil {
				t.Fatal(err)
			}
		}
		if cfg.BigQueryDataSource.ShotEmbeddingTable != "shot_embeddings" {
			t.Errorf("ShotEmbeddingTable = %q, want shot_embeddings", cfg.BigQueryDataSource.ShotEmbeddingTable)
		}
		if !cfg.Shots.Embed {
			t.Error("Shots.Embed = false, want true")
		}
		if cfg.Shots.VisualEmbedding != "none" {
			t.Errorf("Shots.VisualEmbedding = %q, want none", cfg.Shots.VisualEmbedding)
		}
		if cfg.Shots.EmbedConcurrency != 4 {
			t.Errorf("Shots.EmbedConcurrency = %d, want 4", cfg.Shots.EmbedConcurrency)
		}
	})
}

func TestOntologyConfig(t *testing.T) {
	t.Run("omitted defaults to disabled and restricted off", func(t *testing.T) {
		cfg := NewConfig()
		if cfg.Ontology.Enabled {
			t.Error("Ontology.Enabled = true, want false")
		}
		if cfg.Ontology.IncludeRestricted {
			t.Error("Ontology.IncludeRestricted = true, want false")
		}
		if cfg.Ontology.Concurrency != 0 {
			t.Errorf("Ontology.Concurrency = %d, want 0 when omitted", cfg.Ontology.Concurrency)
		}
		if cfg.Ontology.VerifyThinkingLevel != "" {
			t.Errorf("Ontology.VerifyThinkingLevel = %q, want empty when omitted", cfg.Ontology.VerifyThinkingLevel)
		}
	})

	t.Run("repo env.toml defaults", func(t *testing.T) {
		cfg := NewConfig()
		if _, err := toml.DecodeFile(filepath.Join("..", "..", "configs", ".env.toml"), cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Ontology.Enabled || cfg.Ontology.IncludeRestricted ||
			cfg.Ontology.VerifyModel != "critical-flash" ||
			cfg.Ontology.VerifyThinkingLevel != "low" ||
			cfg.Ontology.Concurrency != 6 {
			t.Errorf("repo ontology defaults mismatch: %+v", cfg.Ontology)
		}
	})

	t.Run("decode and Replace copy ontology settings", func(t *testing.T) {
		src := NewConfig()
		raw := `
[ontology]
enabled = true
include_restricted = true
dataset = "ontology"
restricted_dataset = "ontology_restricted"
asset_profile_table = "asset_profile"
segment_concepts_table = "segment_concepts"
grounding_rejects_table = "grounding_rejects"
catalog_path = "configs/ontologies/catalog.toml"
profiles_path = "configs/ontologies/profiles.toml"
verify_model = "critical-flash"
verify_thinking_level = "medium"
concurrency = 6
run_id = "run-123"
`
		if _, err := toml.Decode(raw, src); err != nil {
			t.Fatal(err)
		}
		dst := NewConfig()
		dst.Replace(src)
		if !dst.Ontology.Enabled ||
			!dst.Ontology.IncludeRestricted ||
			dst.Ontology.Dataset != "ontology" ||
			dst.Ontology.RestrictedDataset != "ontology_restricted" ||
			dst.Ontology.AssetProfileTable != "asset_profile" ||
			dst.Ontology.SegmentConceptsTable != "segment_concepts" ||
			dst.Ontology.GroundingRejectsTable != "grounding_rejects" ||
			dst.Ontology.CatalogPath != "configs/ontologies/catalog.toml" ||
			dst.Ontology.ProfilesPath != "configs/ontologies/profiles.toml" ||
			dst.Ontology.VerifyModel != "critical-flash" ||
			dst.Ontology.VerifyThinkingLevel != "medium" ||
			dst.Ontology.Concurrency != 6 ||
			dst.Ontology.RunID != "run-123" {
			t.Errorf("Ontology mismatch after Replace: %+v", dst.Ontology)
		}
	})

	t.Run("ReadConfigBytes resolves absolute, GCP_CONFIG_PREFIX, and CWD paths", func(t *testing.T) {
		ctx := context.Background()
		prefixDir := t.TempDir()
		workDir := t.TempDir()
		absFile := filepath.Join(t.TempDir(), "abs.toml")
		if err := os.WriteFile(absFile, []byte("from-abs"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prefixDir, "shared.toml"), []byte("from-prefix"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "shared.toml"), []byte("from-cwd"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "local-only.toml"), []byte("from-local"), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv(EnvConfigFilePrefix, prefixDir)
		t.Chdir(workDir)

		got, err := ReadConfigBytes(ctx, nil, absFile)
		if err != nil || string(got) != "from-abs" {
			t.Errorf("abs read = (%q, %v), want from-abs", string(got), err)
		}
		got, err = ReadConfigBytes(ctx, nil, "shared.toml")
		if err != nil || string(got) != "from-prefix" {
			t.Errorf("prefix-precedence read = (%q, %v), want from-prefix", string(got), err)
		}
		got, err = ReadConfigBytes(ctx, nil, "local-only.toml")
		if err != nil || string(got) != "from-local" {
			t.Errorf("cwd fallback read = (%q, %v), want from-local", string(got), err)
		}
		if _, err := ReadConfigBytes(ctx, nil, "missing.toml"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("missing read = %v, want not found", err)
		}
		if _, err := ReadConfigBytes(ctx, nil, "gs://bucket-only"); err == nil || !strings.Contains(err.Error(), "invalid GCS URI") {
			t.Errorf("bad gs URI = %v, want invalid GCS URI", err)
		}
		if _, err := ReadConfigBytes(ctx, nil, "gs://bucket/obj.toml"); err == nil || !strings.Contains(err.Error(), "storage client is required") {
			t.Errorf("nil storage client = %v, want storage client required", err)
		}
		if _, err := ReadConfigBytes(ctx, nil, "   "); err == nil {
			t.Errorf("empty path = nil, want error")
		}
	})
}
