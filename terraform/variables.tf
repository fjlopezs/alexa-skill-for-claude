variable "region" {
  type    = string
  default = "us-east-1"
}

variable "aws_profile" {
  type    = string
  default = "personal"
}

variable "function_name" {
  type    = string
  default = "alfred-alexa-skill"
}

variable "alexa_skill_id" {
  description = "Skill ID from the Alexa developer console (amzn1.ask.skill...)"
  type        = string
}

variable "claude_model" {
  type    = string
  default = "claude-haiku-5-5"
}

variable "claude_effort" {
  description = "How much Claude may think; higher levels are slower, so Alfred asks for more time more often"
  type        = string
  default     = "low"

  validation {
    condition     = contains(["low", "medium", "high", "xhigh", "max"], var.claude_effort)
    error_message = "claude_effort must be low, medium, high, xhigh or max."
  }
}

# SecureString created by hand; not managed here so the key never lands in state.
variable "api_key_param" {
  type    = string
  default = "/alfred/anthropic-api-key"
}

variable "default_city" {
  description = "City used for weather when none is said, e.g. \"Santiago, Chile\""
  type        = string
  default     = ""
}

variable "location" {
  description = "Approximate user location for web search (country is ISO 3166-1 alpha-2)"
  type = object({
    city    = optional(string, "")
    region  = optional(string, "")
    country = optional(string, "")
  })
  default = {}
}

variable "lambda_zip" {
  description = "Zip with the Go bootstrap binary, only used when creating the function"
  type        = string
  default     = "../build/alfred.zip"
}

variable "memory_table" {
  type    = string
  default = "alfred-memory"
}

variable "timezone" {
  description = "User's timezone, used for the current date and to date past conversations"
  type        = string
  default     = "America/Santiago"
}

variable "alexa_voice" {
  description = "Voice built into Alexa, used when polly_voice is empty or fails"
  type        = string
  default     = "Miguel"
}

variable "polly_voice" {
  description = "Amazon Polly voice ID, e.g. Andres or Pedro (empty uses alexa_voice only)"
  type        = string
  default     = "Andres"
}

variable "polly_engine" {
  description = "Polly engine; it must support polly_voice"
  type        = string
  default     = "generative"

  validation {
    condition     = contains(["standard", "neural", "long-form", "generative"], var.polly_engine)
    error_message = "polly_engine must be standard, neural, long-form or generative."
  }
}
