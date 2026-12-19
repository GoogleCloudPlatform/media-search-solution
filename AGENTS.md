# Agent guide

This repo is a video ingestion and search pipeline on Google Cloud: uploads to the high-res bucket become proxies,
transcripts, segments with descriptions, embeddings and BigQuery rows (see the README). Agent skills in
`.agents/skills/` turn its procedures into steps a coding agent can follow, with scripts for the facts and human
approval before anything that costs money or changes infrastructure.

## Which skill

| Task | Skill |
| --- | --- |
| Stand up, upgrade or smoke-test a deployment on Google Cloud (Terraform, builds, Cloud Run, config) | `deploy-media-search` |
| Test a PR, release or configuration change on the reference corpus and report it against a baseline | `evaluate-pipeline-quality` |

More skills (configuration, models, operations) will be added one PR at a time.

## Conventions

- **Scripts do the facts.** Checks, status reads and scores are scripts with plain text or JSON output; report their
  numbers, don't estimate them.
- **Ask first** before Terraform apply, bulk uploads, deletions, or anything with a cost.
- **Roles, not model IDs.** The models behind each role are set in `configs/.env.toml`; read them from there.
- **Fresh object names for test uploads.** Each step stores its state on the object, so re-uploading a name resumes
  from finished steps.
- **Public repo.** No internal links, customer names, credentials or third-party data in commits.
