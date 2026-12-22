#!/usr/bin/env bash
set -euo pipefail

# Extract the actual VMRule rather than maintaining a second copy of its expr.
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
rules="$root/config/components/alerts/federation-requests.yaml"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# Every alert names the service and team the platform's catalog gives compute.
owners="$(yq '[.spec.groups[].rules[] | select(.alert) | .labels.service + "/" + .labels.team] | unique | join(",")' "$rules")"
if [ "$owners" != "compute/build" ]; then
  echo "federation alerts name service/team '$owners'; want 'compute/build', the catalog's row" >&2
  exit 1
fi

yq '.spec' "$rules" > "$work/federation-requests.rules.yaml"
cp "$root/test/alerts/federation-requests.test.yaml" "$work/test.yaml"
cd "$work"
promtool check rules federation-requests.rules.yaml
promtool test rules test.yaml
