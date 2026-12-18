{{- /* SPDX-License-Identifier: Apache-2.0 */ -}}
{{- /*
The known-host list of a platform admin (ADR 0139 decision 7, issue #2004), for koinon-api. Empty: the list of
Koinon alone, and no variable.
*/ -}}
{{- define "koinon.knownHostsEnv" -}}
{{- with .Values.agentEnvironment.knownHosts }}
{{- with .add }}
- name: KOINON_KNOWN_HOSTS_ADD
  value: {{ join "," . | quote }}
{{- end }}
{{- with .replace }}
- name: KOINON_KNOWN_HOSTS_REPLACE
  value: {{ join "," . | quote }}
{{- end }}
{{- end }}
{{- end -}}
