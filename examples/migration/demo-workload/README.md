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

## What a real run produced (2026-11-28)

On a real AWS account (eu-north-1) and a real Google Cloud project:

1. The Hermes UI connected both sides. It reused the operator's `aws login` session, updated the
   read-only role with direct IAM calls, installed the Google Cloud CLI from Google's archive, signed
   in with Google, checked the project and turned on 8 APIs.
2. Discovery through the role read 22 resources and 25 relationships, with no denied calls.
3. Assessment: 13 compatible, 7 partial, 2 to re-architect (the DynamoDB table and the IAM role),
   0 blockers, about 30 GB of data to move, and an indicative transfer cost of $1.50 to $5.11. The
   migration plan has 115 steps in 8 phases; 75 need approval and 38 change the source.
4. `hermes migrate generate` wrote a draft target spec: Cloud SQL for PostgreSQL 16, two buckets, and
   Pub/Sub topics with a dead-letter subscription. The EC2 instance, its volume and the DynamoDB table
   went to `UNSUPPORTED.md` with suggested services (Compute Engine through Migrate to Virtual
   Machines, Persistent Disk, Firestore).
5. `hermes state bootstrap` planned and, after approval by plan id, created the state bucket.
   `hermes plan` then planned the target against the real project: 31 resources to create, policy
   checks passed with one warning (a missing label on the private services address). It was not
   applied.

The workload stack was deleted afterwards.
