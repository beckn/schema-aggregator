#!/usr/bin/env bash
# Reproduces: when `go run` of the adapter load check dies before it writes its
# report (module download failure, compile error, panic), the workflow step
# must still say so in the validation report that becomes the public issue.
# Runs the real "Adapter load check" step of each publishing workflow with a
# fake `go` that exits 3 without writing anything.
set -u
root=$(cd "$(dirname "$0")/../.." && pwd)
fail=0
for wf in sync.yml sources-changed.yml; do
  t=$(mktemp -d)
  mkdir -p "$t/bin" "$t/ws"
  printf '#!/bin/sh\nexit 3\n' > "$t/bin/go"; chmod +x "$t/bin/go"
  python3 -I - "$root/.github/workflows/$wf" "$t" <<'PY'
import sys, yaml
wf, t = sys.argv[1:]
d = yaml.safe_load(open(wf))
step = next(s for j in d["jobs"].values() for s in j["steps"] if s.get("id") == "adapterload")
open(t + "/step.sh", "w").write(step["run"].replace("/tmp/", t + "/"))
PY
  echo "All sources passed validation, no upstream deletions detected." > "$t/validation-report.md"
  (cd "$t/ws" && PATH="$t/bin:$PATH" GITHUB_WORKSPACE="$t/ws" bash "$t/step.sh" >/dev/null 2>&1)
  rc=$?
  if [ "$rc" -eq 0 ]; then echo "FAIL $wf: step exited 0 although go run failed"; fail=1; fi
  if ! grep -qi "did not complete" "$t/validation-report.md"; then
    echo "FAIL $wf: report has no 'did not complete' notice; it reads:"; sed 's/^/    /' "$t/validation-report.md"; fail=1
  fi
  rm -rf "$t"
done
[ "$fail" -eq 0 ] && echo "ok"
exit $fail
