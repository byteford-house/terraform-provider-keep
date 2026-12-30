# The two rules of services/svc-keep (keep/correlations/labels-instance.yaml and
# labels-job.yaml): one incident per labels.instance, and per labels.job for alerts
# that carry no labels.instance, each within a 15 minute window.

resource "keep_correlation_rule" "labels_instance" {
  name              = "labels-instance"
  cel_query         = "status == \"firing\""
  timeframe_seconds = 900 # always seconds; time_unit is how Keep's UI shows it
  time_unit         = "minutes"
  grouping_criteria = ["labels.instance"]
  create_on         = "any"
  require_approve   = false
  resolve_on        = "all_resolved"

  # The sqlQuery the Keep UI would store next to the CEL. Optional; see the docs.
  sql_query = jsonencode({
    sql    = "status = :status"
    params = { status = "firing" }
  })
}

resource "keep_correlation_rule" "labels_job" {
  name              = "labels-job"
  cel_query         = "status == \"firing\""
  timeframe_seconds = 900
  time_unit         = "minutes"
  grouping_criteria = ["labels.job"]
  create_on         = "any"
  require_approve   = false
  resolve_on        = "all_resolved"

  sql_query = jsonencode({
    sql    = "status = :status"
    params = { status = "firing" }
  })
}
