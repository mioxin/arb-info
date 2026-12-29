{{/* Settings every pod shares. */}}
{{- define "arb.pod" -}}
automountServiceAccountToken: false
enableServiceLinks: false
securityContext:
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  seccompProfile: {type: RuntimeDefault}
{{- end }}

{{- define "arb.container" -}}
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities: {drop: [ALL]}
{{- end }}

{{/* Port and probes of the four services. */}}
{{- define "arb.probes" -}}
ports: [{containerPort: 8080}]
readinessProbe:
  httpGet: {path: /ready, port: 8080}
  periodSeconds: 3
  timeoutSeconds: 2
livenessProbe:
  httpGet: {path: /health, port: 8080}
  periodSeconds: 10
  timeoutSeconds: 3
  failureThreshold: 6
{{- end }}

{{/* The database login of a service. The argument is the Secret. */}}
{{- define "arb.dsn" -}}
- name: POSTGRES_DSN
  valueFrom: {secretKeyRef: {name: {{ . }}, key: POSTGRES_DSN}}
# Seconds. While PostgreSQL restarts, packets to it get lost, and an attempt to
# connect hangs for longer and longer. Without this limit a service needs about
# as long again to notice that PostgreSQL is back.
- {name: PGCONNECT_TIMEOUT, value: "3"}
{{- end }}

{{/* A pod reads its Secret only at its start. With the version of the Secret in
its template, an upgrade replaces the pods whose Secret has changed. Without
that, the old pods would keep a password that the job provision-roles has just
replaced, would not be ready, and "helm upgrade --wait" would wait for them in
vain. The version is empty in "helm template", which asks no cluster. The
argument is a list of the root context and the Secrets. */}}
{{- define "arb.secret-version" -}}
{{- $namespace := (first .).Release.Namespace -}}
{{- $versions := list -}}
{{- range rest . -}}
{{- $versions = append $versions (dig "metadata" "resourceVersion" "" (lookup "v1" "Secret" $namespace .)) -}}
{{- end -}}
secret-version: {{ join "-" $versions | quote }}
{{- end }}

{{/* The NATS user of a service. The argument is the Secret with its key. */}}
{{- define "arb.nats" -}}
- {name: NATS_URL, value: "nats://nats:4222"}
- name: NATS_NKEY_SEED
  valueFrom: {secretKeyRef: {name: {{ . }}, key: NATS_NKEY_SEED}}
{{- end }}

{{/* The number of pods of a service, for the alert "Service down". make
helm-check compares it with the replicas. */}}
{{- define "arb.expected-processes" -}}
- {name: EXPECTED_PROCESSES, value: {{ . | quote }}}
{{- end }}

{{- define "arb.readiness" -}}
- {name: READINESS_URLS, value: "http://nats:8222/healthz?js-enabled-only=true"}
{{- end }}

{{/* Rules for outgoing connections: the DNS of the cluster, then each target.
The argument is a list of the root context and the targets, "workload:port". */}}
{{- define "arb.egress" -}}
- to: {{ (first .).Values.dns | toJson }}
  ports: [{port: 53, protocol: UDP}, {port: 53, protocol: TCP}]
{{- range rest . }}
{{- $target := splitList ":" . }}
- to: [{podSelector: {matchLabels: {app.kubernetes.io/name: {{ first $target }}}}}]
  ports: [{port: {{ last $target }}}]
{{- end }}
{{- end }}

{{/* A job has one attempt, and a cluster allows the connections of a new pod
only after a moment. So the pod first waits until it reaches the database. */}}
{{- define "arb.wait-for-postgres" -}}
initContainers:
  - name: wait-for-postgres
    image: {{ .Values.images.provisionRoles }}
    {{- include "arb.container" . | nindent 4 }}
    command:
      - sh
      - -c
      - |
        for _ in $(seq 60); do
            # Without -U it fails: the user ID of the pod has no name.
            pg_isready -h postgres -U arb -d arb && exit 0
            sleep 1
        done
        echo "PostgreSQL does not answer at postgres:5432 for 60 s" >&2
        exit 1
    resources:
      requests: {cpu: 50m, memory: 32Mi}
      limits: {memory: 128Mi}
{{- end }}
