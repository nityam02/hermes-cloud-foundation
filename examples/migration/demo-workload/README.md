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

At first boot the instance seeds its own data: 50 customers and 500 orders in PostgreSQL, a plain SQL
dump of that database in the bucket (`db/orders.sql`), a one-line record of the row counts and the
order total (`db/source-check.txt`), and 20 invoice files (`invoices/`). That gives the migration
something real to move and something exact to check.

```bash
# optional: let your Google Cloud project's Storage Transfer service read the bucket, with no access key
SUBJECT=$(curl -s -H "Authorization: Bearer $(gcloud auth application-default print-access-token)" \
  https://storagetransfer.googleapis.com/v1/googleServiceAccounts/<gcp-project> | jq -r .subjectId)

# create (about 10 minutes, mostly the database)
aws cloudformation deploy --region eu-north-1 --stack-name hermes-demo-workload \
  --template-file examples/migration/demo-workload/template.yaml --tags hermes-demo=workload \
  --capabilities CAPABILITY_IAM --parameter-overrides GoogleTransferSubjectId=$SUBJECT

# then in the Hermes UI: Connect, Start discovery with the region eu-north-1, and open the plan

# after Hermes has created the target (hermes plan, then hermes apply --approve <plan id>):
# copy the data and check it (prints MATCH or MISMATCH)
./examples/migration/demo-workload/move-data.sh <gcp-project> <s3-bucket> <GoogleTransferRoleArn output> \
  <target bucket> <Cloud SQL instance> app

# delete everything: empty the versioned bucket first (all versions), then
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

## Moving the data for real (2026-11-29)

The same flow, taken through to a running target with the data in it:

1. The stack above was created again with `GoogleTransferSubjectId` set; the instance seeded the
   database and the bucket (500 orders, 50 customers, 20 invoices, a 24.8 KB dump).
2. Hermes rediscovered the account (its own discovery role and the console's `cf-templates-*` bucket
   are now left out of the assessment, and listed as excluded), generated the target with
   `--account` and `--state-bucket`, and planned it: 30 resources, policy passed.
3. `hermes apply --approve 54fc6e08c9d2` created them in about 7 minutes: Cloud SQL for PostgreSQL 15
   on a private IP, the bucket, Pub/Sub topics with a dead-letter subscription, the VPC with private
   services access, the log bucket and sink.
4. `move-data.sh`:
   - Storage Transfer Service copied the S3 bucket in 21 seconds: 22 of 22 objects, 26.47 KB,
     0 errors. It assumed the stack's federated role; no AWS access key was created.
   - Cloud SQL imported `db/orders.sql` into the database Hermes created.
   - A query on Cloud SQL, exported as CSV, was compared with what the app recorded on AWS:

```text
AWS (RDS PostgreSQL): 500 orders, 2695250 cents in total, 50 customers
Google Cloud (Cloud SQL): 500 orders, 2695250 cents in total, 50 customers
invoice files in Cloud Storage: 20
MATCH
```

What this run did not do: the EC2 instance was not moved (Hermes points to Migrate to Virtual
Machines; it does not run it), the DynamoDB table was not moved (it needs re-architecture), and the
database moved as a one-time dump and import, not by continuous replication with a short cutover
(Database Migration Service, which the plan names for production). The Google Cloud side was deleted afterwards with `hermes destroy`, approved by plan id, and the AWS stack with the steps above.
