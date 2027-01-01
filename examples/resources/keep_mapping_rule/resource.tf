# A topology rule: an alert that carries a "service" attribute is enriched with
# the topology service whose "service" field has the same value (its
# display_name, environment, repository, team, ...). Keep reads the first
# attribute of each group, and it must be a field of Keep's topology services.
resource "keep_mapping_rule" "topology_service" {
  name        = "topology-service"
  description = "Enrich alerts with the topology service they belong to"
  type        = "topology"
  priority    = 10
  matchers    = [["service"]]
}

# A csv rule: rows is the table. The columns named in matchers are compared with
# the alert; the other columns are added to the alert when a row matches.
resource "keep_mapping_rule" "host_service" {
  name     = "host-service"
  type     = "csv"
  matchers = [["host"]]
  rows = [
    { host = "nomad-1", service = "nomad" },
    { host = "pg-1", service = "postgres" },
  ]
}
