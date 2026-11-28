# Demo workload: a small "orders" app on AWS

A CloudFormation template for a realistic little workload to try Hermes discovery, assessment and
planning on a real AWS account:

| Resource | What it stands for | Where Hermes plans to move it on Google Cloud |
|---|---|---|
| EC2 instance (`t3.micro`, nginx) | the web/API server | Compute Engine (Migrate to Virtual Machines), or rebuild as a container on Cloud Run |
| RDS for PostgreSQL (`db.t3.micro`, password in Secrets Manager) | the orders database | Cloud SQL for PostgreSQL, using Database Migration Service (continuous replication, short cutover) |
| S3 bucket (versioned, encrypted, private) | uploads and assets | Cloud Storage, using Storage Transfer Service (batch copy, then event-driven sync) |
| SQS queue and dead-letter queue | order processing | Pub/Sub subscription with a dead-letter topic |
| SNS topic | order events | Pub/Sub topic |
| DynamoDB table | sessions | Firestore (needs re-architecture: the catalog says so) |
| Security groups | network rules | VPC firewall rules |

Nothing is reachable from the internet. It costs a few cents per hour, mostly the instance and the
database.

```bash
# create (about 10 minutes, mostly the database)
aws cloudformation deploy --region eu-north-1 --stack-name hermes-demo-workload \
  --template-file examples/migration/demo-workload/template.yaml --tags hermes-demo=workload

# then in the Hermes UI: Connect, Start discovery with the region eu-north-1, and open the plan

# delete everything (the database has no final snapshot)
aws cloudformation delete-stack --region eu-north-1 --stack-name hermes-demo-workload
```

The console works too: CloudFormation, Create stack, Upload a template file.
