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

variable "location" {
  description = "BigQuery location for ontology datasets (matches media_ds)."
  type        = string
  default     = "US"
}

variable "ontology_dataset_id" {
  description = "BigQuery dataset ID for Tier 1 ontology tables."
  type        = string
  default     = "ontology"
}

variable "enable_restricted_ontology" {
  description = "Whether to provision the separate dataset for Tier 2 (restricted) vocabularies."
  type        = bool
  default     = false
}

variable "restricted_dataset_id" {
  description = "BigQuery dataset ID for Tier 2 (restricted) ontology tables."
  type        = string
  default     = "ontology_restricted"
}
