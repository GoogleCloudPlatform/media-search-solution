#!/usr/bin/env bash
#
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# run_round.sh: run one regression round of the pipeline on a set of the open reference corpus.
#
#   SOURCE=gs://my-bucket/open_corpus_v2 SET=pr SUFFIX=__pr51 bash run_round.sh plan
#   ... bash run_round.sh preflight   # buckets exist, corpus files present with pinned sizes, suffix unused
#   ... bash run_round.sh copy        # copy the set into the high-res bucket as <stem><SUFFIX>.<source extension>, paced
#   ... bash run_round.sh status      # analysis job executions for this round
#
# Settings (environment):
#   SOURCE   required: where test/corpus/get_open_corpus.sh put the files (gs:// prefix)
#   SUFFIX   required: a suffix never used before, starting with "__" (object names keep their step state)
#   SET      smoke | pr | release (default pr)
#   PROJECT, HIRES, LOWRES, REGION, JOB: default to the Terraform outputs, us-central1 and media-analysis-job
#   MANIFEST default: test/corpus/open_corpus_v2.csv in this repo (pass test/corpus/open_corpus_v1.csv for a v1 round)
#   COST_PER_MEDIA_MIN  for the plan's estimate, in USD (default 0.031, measured on release v1.2.0 at list price)
set -euo pipefail

ROOT="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
MANIFEST="${MANIFEST:-$ROOT/test/corpus/open_corpus_v2.csv}"
SET="${SET:-pr}"
REGION="${REGION:-us-central1}"
JOB="${JOB:-media-analysis-job}"
COST_PER_MEDIA_MIN="${COST_PER_MEDIA_MIN:-0.031}"
SHORT_GAP=45
LONG_GAP=60

tf_output() {
  terraform -chdir="$ROOT/build/terraform" output -raw "$1" 2>/dev/null || true
}
PROJECT="${PROJECT:-$(tf_output project_id)}"
HIRES="${HIRES:-$(tf_output high_res_bucket)}"
LOWRES="${LOWRES:-$(tf_output low_res_bucket)}"
HIRES="${HIRES#gs://}"
LOWRES="${LOWRES#gs://}"

need() {
  for v in "$@"; do
    [ -n "${!v:-}" ] || { echo "set $v (see the header of $0)" >&2; exit 2; }
  done
}

case "$SET" in smoke|pr|release) ;; *) echo "SET must be smoke, pr or release" >&2; exit 2 ;; esac

# Files in the set as TSV: file, bytes, duration_s (longest first, so long files start early).
list_set() {
  python3 - "$MANIFEST" "$SET" <<'EOF'
import csv, sys
rows = [r for r in csv.DictReader(open(sys.argv[1], newline="", encoding="utf-8")) if sys.argv[2] in r["sets"].split(";")]
for r in sorted(rows, key=lambda r: -float(r["duration_s"] or 0)):
    print("\t".join([r["file"], r["bytes"], r["duration_s"]]))
EOF
}

cmd="${1:-}"
case "$cmd" in
  plan)
    list_set | python3 -c '
import sys
rows = [l.rstrip("\n").split("\t") for l in sys.stdin if l.strip()]
mins = sum(float(r[2]) for r in rows) / 60
gb = sum(int(r[1]) for r in rows) / 1e9
long_n = sum(1 for r in rows if float(r[2]) >= 1200)
copy_min = ((long_n - 1) * 60 + (len(rows) - long_n) * 45) / 60 if rows else 0
rate = float(sys.argv[1])
for r in rows:
    print(f"  {r[0]:48} {float(r[2]) / 60:7.1f} min")
print(f"{len(rows)} files, {mins:.1f} media minutes, {gb:.2f} GB")
print(f"estimated cost about USD {mins * rate:.2f} at {rate} per media minute (list price; confirm against billing)")
print(f"copying takes about {copy_min:.0f} min; long films then need up to about 90 min to finish")
' "$COST_PER_MEDIA_MIN"
    ;;

  preflight)
    need SOURCE SUFFIX PROJECT HIRES LOWRES
    [[ "$SUFFIX" == __* ]] || { echo "SUFFIX should start with __" >&2; exit 2; }
    gcloud storage buckets describe "gs://$HIRES" --project="$PROJECT" --format="value(name)" >/dev/null
    gcloud storage buckets describe "gs://$LOWRES" --project="$PROJECT" --format="value(name)" >/dev/null
    # ls exits non-zero when nothing matches (the normal case); don't let pipefail end the script.
    used=$({ gcloud storage ls "gs://$HIRES/*${SUFFIX}.*" 2>/dev/null || true; } | wc -l | tr -d ' ')
    [ "$used" -eq 0 ] || { echo "suffix $SUFFIX is already used by $used objects in gs://$HIRES; pick a new one" >&2; exit 1; }
    bad=0
    while IFS=$'\t' read -r file bytes _; do
      got=$(gcloud storage objects describe "${SOURCE%/}/$file" --format="value(size)" 2>/dev/null || true)
      if [ "$got" != "$bytes" ]; then
        echo "corpus file missing or wrong size: ${SOURCE%/}/$file (got '${got}', pinned $bytes)"; bad=$((bad + 1))
      fi
    done < <(list_set)
    [ "$bad" -eq 0 ] || { echo "$bad corpus files need fetching again (test/corpus/get_open_corpus.sh)" >&2; exit 1; }
    echo "preflight ok: project $PROJECT, gs://$HIRES and gs://$LOWRES exist, set $SET present in $SOURCE, suffix $SUFFIX unused"
    ;;

  copy)
    need SOURCE SUFFIX PROJECT HIRES
    out="round_${SUFFIX#__}.tsv"
    # file: the name the analysis job works on (the proxy is always <stem><SUFFIX>.mp4);
    # hires_object: the copy, which keeps the source's extension (.avi, .webm, .mkv, .mpg, .mov or .mp4).
    printf 'file\tsource\tbytes\tcopied_at_utc\thires_object\n' > "$out"
    n=0
    while IFS=$'\t' read -r file bytes duration; do
      stem="${file%.*}"
      ext="${file##*.}"
      if [ "$n" -gt 0 ]; then
        if [ "${duration%.*}" -ge 1200 ]; then sleep "$LONG_GAP"; else sleep "$SHORT_GAP"; fi
      fi
      gcloud storage cp "${SOURCE%/}/$file" "gs://$HIRES/${stem}${SUFFIX}.${ext}" --project="$PROJECT" --no-user-output-enabled
      printf '%s\t%s\t%s\t%s\t%s\n' "${stem}${SUFFIX}.mp4" "${SOURCE%/}/$file" "$bytes" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
        "${stem}${SUFFIX}.${ext}" >> "$out"
      n=$((n + 1))
      echo "copied $n: ${stem}${SUFFIX}.${ext}"
    done < <(list_set)
    echo "wrote $out; first copy at $(awk -F'\t' 'NR==2{print $4}' "$out") (use it as --since when scoring)"
    ;;

  status)
    need SUFFIX PROJECT
    gcloud run jobs executions list --job="$JOB" --region="$REGION" --project="$PROJECT" --limit=200 --format=json |
      python3 -c '
import collections, json, sys
suffix = sys.argv[1] + ".mp4"
runs = {}
for e in json.load(sys.stdin):
    env = {kv.get("name"): kv.get("value") for c in e.get("spec", {}).get("template", {}).get("spec", {}).get("containers", []) or []
           for kv in c.get("env") or []}
    f = (env.get("INPUT_FILE") or "").rsplit("/", 1)[-1]
    if f.endswith(suffix):
        st = e.get("status", {})
        state = "running" if st.get("runningCount") else ("succeeded" if st.get("succeededCount") else ("failed" if st.get("failedCount") else "pending"))
        runs[f] = (state, st.get("retriedCount", 0), st.get("startTime"), st.get("completionTime"))
c = collections.Counter(v[0] for v in runs.values())
for f, (state, retried, start, end) in sorted(runs.items()):
    print(f"  {state:9} retries {retried or 0}  {f}")
print(f"{len(runs)} executions: " + ", ".join(f"{k} {v}" for k, v in sorted(c.items())))
' "$SUFFIX"
    ;;

  *)
    sed -n '17,32p' "$0"
    exit 1
    ;;
esac
