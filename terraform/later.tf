# Slow answers: the Lambda invokes itself in the background (see code/later.go).
resource "aws_iam_role_policy" "invoke_self" {
  name = "invoke-self"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "lambda:InvokeFunction"
      Resource = aws_lambda_function.alfred.arn
    }]
  })
}

# The user is waiting: a late retry would be useless.
resource "aws_lambda_function_event_invoke_config" "alfred" {
  function_name                = aws_lambda_function.alfred.function_name
  maximum_retry_attempts       = 0
  maximum_event_age_in_seconds = 60
}
