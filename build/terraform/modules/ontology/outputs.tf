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

output "ontology_dataset_id" {
  description = "BigQuery dataset ID for the Tier 1 ontology registry."
  value       = google_bigquery_dataset.ontology.dataset_id
}

output "restricted_dataset_id" {
  description = "BigQuery dataset ID for the opt-in Tier 2 ontology registry (empty when disabled)."
  value       = var.enable_restricted_ontology ? google_bigquery_dataset.ontology_restricted[0].dataset_id : ""
}
