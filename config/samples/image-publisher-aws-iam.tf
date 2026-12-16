# AWS resources of the image publisher (see "Karpenter nodes" in the README): a staging bucket, the
# VM Import service role and a policy for whatever identity the publish Job runs as. One set per
# AWS account is enough; every cluster in it can share the bucket. Adjust and apply with Terraform
# or OpenTofu; the same permissions work as plain JSON policies.

variable "bucket_name" {
  description = "Staging bucket, imagePublisher.aws.bucket"
  type        = string
}

resource "aws_s3_bucket" "images" {
  bucket = var.bucket_name
}

resource "aws_s3_bucket_public_access_block" "images" {
  bucket                  = aws_s3_bucket.images.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

# The publisher removes its own objects; this only cleans up after a failed publish.
resource "aws_s3_bucket_lifecycle_configuration" "images" {
  bucket = aws_s3_bucket.images.id

  rule {
    id     = "expire-staged-images"
    status = "Enabled"
    filter {}
    expiration {
      days = 1
    }
    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }
}

# ec2:ImportSnapshot requires a role with exactly this name; it is account-wide. If it exists
# already, import it (terraform import aws_iam_role.vmimport vmimport) and add the bucket access.
resource "aws_iam_role" "vmimport" {
  name = "vmimport"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "vmie.amazonaws.com" }
      Action    = "sts:AssumeRole"
      Condition = { StringEquals = { "sts:Externalid" = "vmimport" } }
    }]
  })
}

resource "aws_iam_role_policy" "vmimport" {
  name = "vmimport"
  role = aws_iam_role.vmimport.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["s3:GetBucketLocation", "s3:GetObject", "s3:ListBucket"]
        Resource = [aws_s3_bucket.images.arn, "${aws_s3_bucket.images.arn}/*"]
      },
      {
        Effect   = "Allow"
        Action   = ["ec2:ModifySnapshotAttribute", "ec2:CopySnapshot", "ec2:RegisterImage", "ec2:Describe*"]
        Resource = "*"
      },
    ]
  })
}

# Attach this to the role of the publish Job (IRSA, Pod Identity) or to an IAM user.
resource "aws_iam_policy" "publisher" {
  name = "kangal-patch-image-publisher"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "StageImage"
        Effect = "Allow"
        Action = [
          "s3:PutObject", "s3:GetObject", "s3:DeleteObject",
          "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts",
        ]
        Resource = "${aws_s3_bucket.images.arn}/*"
      },
      {
        Sid      = "ListStagingBucket"
        Effect   = "Allow"
        Action   = ["s3:ListBucket", "s3:GetBucketLocation"]
        Resource = aws_s3_bucket.images.arn
      },
      {
        Sid       = "PassVmimportRole"
        Effect    = "Allow"
        Action    = "iam:PassRole"
        Resource  = aws_iam_role.vmimport.arn
        Condition = { StringEquals = { "iam:PassedToService" = "vmie.amazonaws.com" } }
      },
      {
        Sid    = "PublishImage"
        Effect = "Allow"
        Action = [
          "ec2:ImportSnapshot", "ec2:DescribeImportSnapshotTasks", "ec2:DescribeSnapshots",
          "ec2:RegisterImage", "ec2:DescribeImages", "ec2:CreateTags",
        ]
        Resource = "*"
      },
    ]
  })
}
