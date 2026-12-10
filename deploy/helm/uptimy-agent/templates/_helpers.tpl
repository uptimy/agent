{{- define "uptimy-agent.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "uptimy-agent.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "uptimy-agent.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "uptimy-agent.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "uptimy-agent.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/* S3_* env for the snapshot bucket, in the agent and the restore init container. */}}
{{- define "uptimy-agent.s3Env" -}}
            {{- with .Values.snapshots.s3 }}
            {{- if .bucket }}
            {{- if not .existingSecret }}{{ fail "snapshots.s3.existingSecret is required: a Secret with S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY" }}{{ end }}
            {{- if not .endpoint }}{{ fail "snapshots.s3.endpoint is required" }}{{ end }}
            - name: S3_ENDPOINT
              value: {{ .endpoint | quote }}
            - name: S3_BUCKET
              value: {{ .bucket | quote }}
            {{- with .region }}
            - name: S3_REGION
              value: {{ . | quote }}
            {{- end }}
            {{- with .prefix }}
            - name: S3_PREFIX
              value: {{ . | quote }}
            {{- end }}
            - name: S3_ACCESS_KEY_ID
              valueFrom: { secretKeyRef: { name: {{ .existingSecret }}, key: S3_ACCESS_KEY_ID } }
            - name: S3_SECRET_ACCESS_KEY
              valueFrom: { secretKeyRef: { name: {{ .existingSecret }}, key: S3_SECRET_ACCESS_KEY } }
            {{- end }}
            {{- end }}
{{- end }}

{{/* What Litestream's sidecar and init container share: keys, volumes, security. */}}
{{- define "uptimy-agent.litestreamContainer" -}}
env:
  # Read by Litestream as they are; expanded into its YAML, a key with a
  # character like ": " would break the file.
  - name: LITESTREAM_ACCESS_KEY_ID
    valueFrom: { secretKeyRef: { name: {{ .Values.snapshots.s3.existingSecret }}, key: S3_ACCESS_KEY_ID } }
  - name: LITESTREAM_SECRET_ACCESS_KEY
    valueFrom: { secretKeyRef: { name: {{ .Values.snapshots.s3.existingSecret }}, key: S3_SECRET_ACCESS_KEY } }
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: ["ALL"]
volumeMounts:
  - name: data
    mountPath: /data
  - name: litestream
    mountPath: /etc/litestream.yml
    subPath: litestream.yml
    readOnly: true
{{- end }}
