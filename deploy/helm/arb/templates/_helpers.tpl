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
{{- end }}

{{- define "arb.readiness" -}}
- {name: READINESS_URLS, value: "http://nats:8222/healthz?js-enabled-only=true"}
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
