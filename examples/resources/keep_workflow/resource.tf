# A workflow as in Keep's workflow files: when a Grafana alert fires, write a line
# to the console of Keep. The text is compared as a document, so the formatting
# Keep stores it in (sorted keys, its own quoting) is not a change.
resource "keep_workflow" "log_grafana_alerts" {
  yaml = <<-EOT
    workflow:
      id: log-grafana-alerts
      name: Log Grafana alerts
      description: Write the alerts of Grafana to the console
      triggers:
        - type: alert
          filters:
            - key: source
              value: grafana
      actions:
        - name: log-alert
          provider:
            type: console
            with:
              message: "Alert {{ alert.name }} is {{ alert.status }}"
  EOT
}
