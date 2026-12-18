{{- /* "true" when Spock and init-spock verify server certificates.
       pgEdge.verifyServerCerts true or false decides. When it's not set, verify
       only when the chart issues every node's server certificate: provisionCerts
       is on, no node configures server TLS itself, and there are no
       externalNodes, whose certificates another cluster serves. Otherwise an
       upgrade would wait on servers that can't pass verification. */ -}}
{{- define "pgedge.verifyServerCerts" -}}
{{- $v := lower (toString .Values.pgEdge.verifyServerCerts) -}}
{{- if not (has $v (list "true" "false" "" "<nil>")) -}}
  {{- fail (printf "pgEdge.verifyServerCerts must be true, false or unset, got %q" (toString .Values.pgEdge.verifyServerCerts)) -}}
{{- end -}}
{{- if eq $v "true" }}true
{{- else if and (ne $v "false") .Values.pgEdge.provisionCerts (not .Values.pgEdge.externalNodes) (not (include "pgedge.userServerTLS" .)) }}true
{{- end -}}
{{- end -}}

{{- /* Non-empty when a node's clusterSpec, merged with the global one, sets
       certificates.serverTLSSecret or certificates.serverCASecret. */ -}}
{{- define "pgedge.userServerTLS" -}}
{{- range $node := .Values.pgEdge.nodes -}}
{{- $spec := mergeOverwrite (deepCopy (default dict $.Values.pgEdge.clusterSpec)) (default dict $node.clusterSpec) -}}
{{- if or (dig "certificates" "serverTLSSecret" "" $spec) (dig "certificates" "serverCASecret" "" $spec) }}true{{ end -}}
{{- end -}}
{{- end -}}

{{- define "validate.newNodes" -}}
{{- if and .Release.IsUpgrade .Values.pgEdge.initSpock }}
  {{- $cfgName := printf "%s-config" .Values.pgEdge.appName }}
  {{- $oldCfg := lookup "v1" "ConfigMap" .Release.Namespace $cfgName }}
  {{- $oldNames := dict }}
  {{- if $oldCfg }}
    {{- $parsed := fromYamlArray ($oldCfg.data.nodes | default "") }}
    {{- range $parsed }}
      {{- $oldName := default "" (get . "name") }}
      {{- if ne $oldName "" }}
        {{- $_ := set $oldNames $oldName true }}
      {{- end }}
    {{- end }}
  {{- end }}

  {{- $all := concat (default (list) .Values.pgEdge.nodes) (default (list) .Values.pgEdge.externalNodes) }}
  {{- range $n := $all }}
    {{- $name := default "" (get $n "name") }}
    {{- $bootstrap := (get $n "bootstrap" | default dict) }}
    {{- $mode := default "" (get $bootstrap "mode") }}

    {{- if not (hasKey $oldNames $name) }}
      {{- if eq $mode "" }}
        {{ fail (printf "New node %s must specify bootstrap.mode" $name) }}
      {{- end }}
    {{- else }}
      {{- if ne $mode "" }}
        {{ fail (printf "Existing node %s cannot be re-bootstrapped (bootstrap.mode=%s)" $name $mode) }}
      {{- end }}
    {{- end }}
  {{- end }}
{{- end }}
{{- end }}
