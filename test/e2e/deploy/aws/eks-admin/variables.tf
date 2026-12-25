variable "sso_user_name" {
  description = "The Identity Center user who gets the permission set"
  type        = string
}

variable "budget_email" {
  description = "Where the budget alerts go"
  type        = string
}

variable "identity_center_region" {
  description = "The region of the Identity Center instance: sso_region in ~/.aws/config"
  type        = string
  default     = "us-east-1"
}

variable "budget_usd" {
  description = "The most the whole account should cost in a month"
  type        = number
  default     = 200
}
