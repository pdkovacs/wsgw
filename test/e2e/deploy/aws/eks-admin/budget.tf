# Covers the whole account, not only what has our tag: AWS can filter costs by a tag only after the tag has been in use
# for a while and has been activated for billing. The alerts lag behind the spending by hours.
resource "aws_budgets_budget" "monthly" {
  name         = "wsgw-e2e-eks"
  budget_type  = "COST"
  time_unit    = "MONTHLY"
  limit_amount = tostring(var.budget_usd)
  limit_unit   = "USD"

  dynamic "notification" {
    for_each = [25, 50, 100] # percent
    content {
      notification_type          = "ACTUAL"
      comparison_operator        = "GREATER_THAN"
      threshold                  = notification.value
      threshold_type             = "PERCENTAGE"
      subscriber_email_addresses = [var.budget_email]
    }
  }
}
