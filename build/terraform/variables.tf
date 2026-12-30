// Copyright 2024 Google, LLC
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

variable "project_id" {
  type    = string
  default = ""
}

variable "region" {
  type    = string
  default = "us-central1"
}

variable "media_low_res_schema_name" {
  type    = string
  default = "media_low_res_schema"
}

variable "low_res_bucket" {
  type = string
}

variable "high_res_bucket" {
  type = string
}

variable "config_bucket" {
  type = string
}

variable "enable_restricted_ontology" {
  description = "Whether to provision the separate ontology_restricted BigQuery dataset for Tier 2 vocabularies."
  type        = bool
  default     = false
}
