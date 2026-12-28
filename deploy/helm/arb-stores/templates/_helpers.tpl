{{/* Settings every pod shares. The argument is the user and group ID. */}}
{{- define "arb-stores.pod" -}}
automountServiceAccountToken: false
enableServiceLinks: false
securityContext:
  runAsNonRoot: true
  runAsUser: {{ .user }}
  runAsGroup: {{ .group }}
  fsGroup: {{ .group }}
  # Not at every start for every file of a large volume.
  fsGroupChangePolicy: OnRootMismatch
  seccompProfile: {type: RuntimeDefault}
{{- end }}

{{- define "arb-stores.container" -}}
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities: {drop: [ALL]}
{{- end }}

{{/* The data volume. It has no owner in Helm: an upgrade or an uninstall
leaves it. The argument holds the storage values and the size. */}}
{{- define "arb-stores.volume" -}}
persistentVolumeClaimRetentionPolicy: {whenDeleted: Retain, whenScaled: Retain}
volumeClaimTemplates:
  - metadata: {name: data}
    spec:
      accessModes: [ReadWriteOnce]
      storageClassName: {{ .storage.className }}
      resources: {requests: {storage: {{ .size }}}}
{{- end }}
