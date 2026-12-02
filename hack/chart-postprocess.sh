#!/usr/bin/env bash
# Adds what the helm/v2-alpha plugin does not produce on its own:
#  - the ValidatingAdmissionPolicy objects (the plugin names extras files after
#    metadata.name, so a policy and its same-named binding collide and the
#    policy is lost). Every ValidatingAdmissionPolicy and binding in
#    dist/install.yaml is re-emitted here behind admissionPolicy.enabled (needs
#    Kubernetes 1.30), selected by kind, so a policy added later needs no change
#    here: orchestrator-secrets and orchestrator-runners confine each on-demand
#    orchestrator to its own work orders, and runner-locks lets a runner pod
#    that runs the access check create only its own ClaudeRunnerLock,
#  - the runner/orchestrator PodMonitor behind prometheus.enabled,
#  - the manager flags surfaced as values (and --hook-image,
#    --apiserver-endpoints), the chart-specific
#    values, and removal of the plugin's unpinned workflow and install-helm.
# Idempotent: safe to run on an already post-processed chart.
set -euo pipefail
chart=dist/chart
installer=dist/install.yaml
prefix=$(awk '/^namePrefix:/{print $2}' config/default/kustomization.yaml)
helper='claude-selfhosted-operator.resourceName'

# Admission policies and bindings, one file per object, names templated, each
# wrapped in admissionPolicy.enabled. The files are rewritten on every run.
awk -v prefix="$prefix" -v helper="$helper" -v dir="$chart/templates/extras" '
function flush(   i, suffix, file) {
  if (kind == "ValidatingAdmissionPolicy" || kind == "ValidatingAdmissionPolicyBinding") {
    suffix = substr(name, length(prefix) + 1)
    file = dir "/" suffix (kind == "ValidatingAdmissionPolicy" ? "-policy.yaml" : "-binding.yaml")
    print "{{- if .Values.admissionPolicy.enabled }}" > file
    for (i = 1; i <= n; i++) print doc[i] > file
    print "{{- end }}" > file
    close(file)
    system("rm -f \"" dir "/" suffix ".yaml\"")
  }
  n = 0; kind = ""; name = ""
}
/^---$/ { flush(); next }
{
  line = $0
  if (line ~ /^kind: /) kind = substr(line, 7)
  if (line ~ /^  namespace: /) next
  if (line ~ /^  (name|policyName): /) {
    key = line; sub(/: .*/, "", key)
    value = line; sub(/^  [a-zA-Z]+: /, "", value)
    if (key == "  name") name = value
    line = key ": {{ include \"" helper "\" (dict \"suffix\" \"" substr(value, length(prefix) + 1) "\" \"context\" $) }}"
  }
  doc[++n] = line
}
END { flush() }
' "$installer"

# PodMonitor for runner and orchestrator pods (mirrors config/prometheus/podmonitor.yaml).
mkdir -p "$chart/templates/prometheus"
cat > "$chart/templates/prometheus/runner-metrics-podmonitor.yaml" <<'EOP'
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  labels:
    app.kubernetes.io/managed-by: {{ .Release.Service }}
    app.kubernetes.io/name: {{ include "claude-selfhosted-operator.name" . }}
    helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
    app.kubernetes.io/instance: {{ .Release.Name }}
    {{- with .Values.prometheus.labels }}
    {{- with omit . "app.kubernetes.io/managed-by" "app.kubernetes.io/name" "helm.sh/chart" "app.kubernetes.io/instance" }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
    {{- end }}
  name: {{ include "claude-selfhosted-operator.resourceName" (dict "suffix" "runner-metrics" "context" $) }}
  namespace: {{ .Release.Namespace }}
spec:
  namespaceSelector:
    any: true
  selector:
    matchLabels:
      app.kubernetes.io/part-of: claude-code-self-hosted-runner
  podMetricsEndpoints:
    - port: health
      path: /metrics
      interval: 30s
EOP
for f in "$chart"/templates/prometheus/*podmonitor*.yaml; do
  [ -f "$f" ] || continue
  grep -q 'prometheus.enabled' "$f" && continue
  { echo '{{- if .Values.prometheus.enabled }}'; cat "$f"; echo '{{- end }}'; } > "$f.tmp" && mv "$f.tmp" "$f"
done

# Manager flags surfaced as values. --hook-image reuses the container image
# expression so the on-demand hook always matches the manager image.
manager="$chart/templates/manager/manager.yaml"
if ! grep -q -- '--hook-image=' "$manager"; then
  awk '
    /^        image: "/ { img = $0; sub(/^        image: "/, "", img); sub(/"$/, "", img) }
    { lines[++n] = $0 }
    END {
      for (i = 1; i <= n; i++) {
        print lines[i]
        if (lines[i] ~ /- --health-probe-bind-address=/) {
          print "        - \"--hook-image=" img "\""
          print "        - \"--watch-namespaces={{ include \"claude-selfhosted-operator.watchNamespaces\" . }}\""
          print "        {{- with .Values.tracing.endpoint }}"
          print "        - \"--tracing-endpoint={{ . }}\""
          print "        {{- end }}"
          print "        - \"--tracing-sample-ratio={{ .Values.tracing.sampleRatio }}\""
        }
      }
    }' "$manager" > "$manager.tmp" && mv "$manager.tmp" "$manager"
fi

# --apiserver-endpoints only when the list is set; empty keeps the
# default/kubernetes Endpoints read.
if ! grep -q -- '--apiserver-endpoints=' "$manager"; then
  awk '
    { print }
    /- "--tracing-sample-ratio=/ {
      print "        {{- with .Values.networkPolicy.apiServerEndpoints }}"
      print "        - \"--apiserver-endpoints={{ join \",\" . }}\""
      print "        {{- end }}"
    }' "$manager" > "$manager.tmp" && mv "$manager.tmp" "$manager"
fi

# The effective --watch-namespaces: the value, or the release namespace when
# rbac.namespaced=true leaves it empty (a Role cannot grant the cluster-wide
# list and watch that an empty flag asks for).
cat > "$chart/templates/_watch.tpl" <<'EOT'
{{/*
Effective --watch-namespaces: the watchNamespaces value, or the release
namespace when rbac.namespaced=true and the value is empty, since a Role
cannot grant the cluster-wide list and watch an empty value asks for.
*/}}
{{- define "claude-selfhosted-operator.watchNamespaces" -}}
{{- if .Values.watchNamespaces }}{{ .Values.watchNamespaces }}{{ else if .Values.rbac.namespaced }}{{ .Release.Namespace }}{{ end }}
{{- end }}
EOT

# With rbac.namespaced=true, each namespace in the watch list other than the
# release namespace gets a copy of the manager Role (rules from controller-gen's
# config/rbac/role.yaml, so they cannot drift from manager-role.yaml) and a
# RoleBinding to the manager ServiceAccount.
{
cat <<'EOT'
{{- /*
With rbac.namespaced=true, every namespace in watchNamespaces other than the
release namespace gets a copy of the manager Role and a RoleBinding to the
manager ServiceAccount, so ClaudeEnvironments there need no hand-made RBAC.
The namespaces must exist. The rules are controller-gen's config/rbac/role.yaml,
copied here by hack/chart-postprocess.sh.
*/}}
{{- if .Values.rbac.namespaced }}
{{- range $ns := splitList "," (include "claude-selfhosted-operator.watchNamespaces" .) }}
{{- $ns = trim $ns }}
{{- if and $ns (ne $ns $.Release.Namespace) }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  namespace: {{ $ns }}
  name: {{ include "claude-selfhosted-operator.resourceName" (dict "suffix" "manager-role" "context" $) }}
EOT
sed -n '/^rules:/,$p' config/rbac/role.yaml
cat <<'EOT'
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  namespace: {{ $ns }}
  labels:
    app.kubernetes.io/managed-by: {{ $.Release.Service }}
    app.kubernetes.io/name: {{ include "claude-selfhosted-operator.name" $ }}
    helm.sh/chart: {{ $.Chart.Name }}-{{ $.Chart.Version | replace "+" "_" }}
    app.kubernetes.io/instance: {{ $.Release.Name }}
  name: {{ include "claude-selfhosted-operator.resourceName" (dict "suffix" "manager-rolebinding" "context" $) }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: {{ include "claude-selfhosted-operator.resourceName" (dict "suffix" "manager-role" "context" $) }}
subjects:
- kind: ServiceAccount
  name: {{ include "claude-selfhosted-operator.serviceAccountName" $ }}
  namespace: {{ $.Release.Namespace }}
{{- end }}
{{- end }}
{{- end }}
EOT
} > "$chart/templates/rbac/manager-watch-namespaces.yaml"

# rbac.namespaced now also covers the watch list.
sed -i.bak 's|^\(  ##\{0,1\}\) - true: Role/RoleBinding (release namespace only)$|\1 - true: Role/RoleBinding in the release namespace and in each namespace of watchNamespaces|' "$chart/values.yaml" && rm -f "$chart/values.yaml.bak"

# OPERATOR_IMAGE is superseded by --hook-image above; drop the literal the
# plugin copies from the installer so it cannot drift from manager.image.
awk '
  /^  env:$/ { getline n1; if (n1 ~ /^    - name: OPERATOR_IMAGE$/) { getline; print "  env: []"; next } print; print n1; next }
  { print }
' "$chart/values.yaml" > "$chart/values.yaml.tmp" && mv "$chart/values.yaml.tmp" "$chart/values.yaml"

# Plugin side files: its kind-based chart workflow installs unpinned tools and
# duplicates the lint in test.yml, and install-helm pipes curl into bash.
rm -f .github/workflows/test-chart.yml
if grep -q '^install-helm:' Makefile; then
  sed -i.bak -e '/^\.PHONY: install-helm$/,/^$/d' -e 's/^helm-deploy: install-helm /helm-deploy: /' Makefile && rm -f Makefile.bak
fi

# The orchestrator's API server addresses, under the plugin's networkPolicy key.
if ! grep -q '^  apiServerEndpoints:' "$chart/values.yaml"; then
  awk '
    { print }
    /^networkPolicy:$/ { inblock = 1; next }
    inblock && /^  enabled: / {
      print ""
      print "  ## API server addresses (ip:port, IPv6 bracketed) for the egress NetworkPolicies"
      print "  ## of on-demand orchestrators and of runner pods that run the access check."
      print "  ## Empty reads the default/kubernetes Endpoints, which rbac.namespaced=true does"
      print "  ## not grant: in that mode this list is required whenever an on-demand environment,"
      print "  ## or a fixed fleet or warm pool with an access list, enables"
      print "  ## spec.runner.networkPolicy."
      print "  ## Find the values with: kubectl get endpoints kubernetes -n default"
      print "  apiServerEndpoints: []"
      inblock = 0
    }' "$chart/values.yaml" > "$chart/values.yaml.tmp" && mv "$chart/values.yaml.tmp" "$chart/values.yaml"
fi

grep -q '^admissionPolicy:' "$chart/values.yaml" || cat >> "$chart/values.yaml" <<'EOV'

admissionPolicy:
  # -- Install the ValidatingAdmissionPolicies: orchestrator-secrets and
  # orchestrator-runners confine each on-demand orchestrator ServiceAccount to its own
  # work orders, and runner-locks lets a runner pod that runs the access check (fixed
  # fleets and warm pools with an access list) create only its own ClaudeRunnerLock.
  # Needs Kubernetes 1.30 or later; set to false on older clusters.
  enabled: true

## Namespaces the manager watches, comma-separated. Empty watches all namespaces, or only
## the release namespace when rbac.namespaced is true; with rbac.namespaced, each listed
## namespace other than the release namespace also gets a copy of the manager Role and a
## RoleBinding, and the namespaces must exist (manager flag --watch-namespaces).
watchNamespaces: ""
tracing:
  # -- OTLP gRPC endpoint for traces; empty falls back to $OTEL_EXPORTER_OTLP_ENDPOINT,
  # and tracing stays off when neither is set (manager flag --tracing-endpoint).
  endpoint: ""
  # -- Fraction of root spans sampled; the manager flag is tracing-sample-ratio.
  sampleRatio: 0.1
EOV

# Chart metadata the plugin leaves generic: description, home, sources,
# maintainers and keywords, read by Artifact Hub and the GHCR package page.
chart_meta() {
  sed -i.bak \
    -e 's|^description: .*|description: Runs Claude Code self-hosted environments on Kubernetes as fixed or on-demand runner fleets|' \
    "$chart/Chart.yaml" && rm -f "$chart/Chart.yaml.bak"
  grep -q '^home:' "$chart/Chart.yaml" || cat >> "$chart/Chart.yaml" <<'EOM'

home: https://github.com/AhmadMasry/claude-self-hosted-environment-operator
sources:
  - https://github.com/AhmadMasry/claude-self-hosted-environment-operator
maintainers:
  - name: Ahmad Al-Masry
    url: https://github.com/AhmadMasry
EOM
  grep -q '  - claude-code' "$chart/Chart.yaml" || sed -i.bak \
    -e 's|^  - operator$|  - operator\n  - claude\n  - claude-code\n  - anthropic\n  - self-hosted\n  - ai-agents|' \
    "$chart/Chart.yaml" && rm -f "$chart/Chart.yaml.bak"
}
chart_meta

# The plugin comments values with "## text" blocks; helm-docs reads "# -- text"
# (continuation lines "# text"). Convert each block that precedes a value, and
# keep blocks that precede a commented-out example or a blank line as plain
# comments. Idempotent: a "# --" line and the "# text" lines that follow it
# are a converted block and pass through untouched, so a second run (CI runs
# the script twice) changes nothing.
awk '
  function emit(desc,    i) {
    for (i = 1; i <= n; i++) print ind (i == 1 && desc ? "# -- " : "# ") buf[i]
    n = 0
  }
  /^[ \t]*# -- / { conv = 1; print; next }
  conv && /^[ \t]*# / { print; next }
  { conv = 0 }
  /^[ \t]*##([ \t]|$)/ || /^[ \t]*# [A-Z]/ {
    # "## text" blocks, and single-hash prose ("# Capitalised text", never a
    # commented-out key, which is lower-case).
    match($0, /^[ \t]*/); ind = substr($0, 1, RLENGTH)
    t = $0; sub(/^[ \t]*##?[ \t]?/, "", t)
    if (t != "") buf[++n] = t
    next
  }
  {
    # A description is attached only to a leaf value; a block before a parent
    # key (nothing after the colon), a commented-out example or a blank line
    # stays a plain comment, or helm-docs would print the whole object as the
    # default of the parent.
    if (n > 0) emit(!($0 ~ /^[ \t]*#/ || $0 ~ /^[ \t]*$/ || $0 ~ /^[ \t]*[A-Za-z0-9_.-]+:[ \t]*$/))
    print
  }
  END { if (n > 0) emit(0) }
' "$chart/values.yaml" > "$chart/values.yaml.tmp" && mv "$chart/values.yaml.tmp" "$chart/values.yaml"
