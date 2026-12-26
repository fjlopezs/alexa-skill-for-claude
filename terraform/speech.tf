# Speech audio for voices Alexa doesn't offer. Alexa plays it through
# short-lived presigned URLs, so the bucket stays private.
locals {
  use_polly = var.polly_voice != ""
}

resource "aws_s3_bucket" "audio" {
  count         = local.use_polly ? 1 : 0
  bucket        = "${var.function_name}-audio-${data.aws_caller_identity.current.account_id}"
  force_destroy = true # only generated audio
}

resource "aws_s3_bucket_public_access_block" "audio" {
  count                   = local.use_polly ? 1 : 0
  bucket                  = aws_s3_bucket.audio[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

# Answers may be personal: delete them after a day. Fixed phrases are reused.
resource "aws_s3_bucket_lifecycle_configuration" "audio" {
  count  = local.use_polly ? 1 : 0
  bucket = aws_s3_bucket.audio[0].id

  rule {
    id     = "expire-answers"
    status = "Enabled"
    filter {
      prefix = "answers/"
    }
    expiration {
      days = 1
    }
  }
}

resource "aws_iam_role_policy" "speech" {
  count = local.use_polly ? 1 : 0
  name  = "polly-speech"
  role  = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "polly:SynthesizeSpeech"
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["s3:GetObject", "s3:PutObject"]
        Resource = "${aws_s3_bucket.audio[0].arn}/*"
      },
    ]
  })
}
