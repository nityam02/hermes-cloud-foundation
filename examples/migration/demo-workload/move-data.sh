#!/usr/bin/env bash
# Moves the demo workload's data from AWS to Google Cloud with Google's own services, then checks it.
#
#   ./move-data.sh <gcp-project> <s3-bucket> <aws-transfer-role-arn> <gcs-bucket> <cloudsql-instance> [database]
#
# 1. Storage Transfer Service copies the S3 bucket (invoices and the PostgreSQL dump) to Cloud Storage.
#    It assumes an AWS role that trusts only this project's transfer service account (federation):
#    no AWS access key exists anywhere.
# 2. Cloud SQL imports the dump into the database Hermes created.
# 3. A query on Cloud SQL (exported as CSV) is compared with the counts the app recorded on AWS.
#
# Uses your Application Default Credentials (gcloud auth application-default login). Hermes's plan for
# this workload names these steps ("Run the initial bulk transfer", "Start the initial load");
# this script runs them for the demo.
set -euo pipefail

PROJECT=$1 S3_BUCKET=$2 ROLE_ARN=$3 GCS_BUCKET=$4 INSTANCE=$5 DB=${6:-app}
GCLOUD=${GCLOUD:-gcloud}
TOKEN=$("$GCLOUD" auth application-default print-access-token </dev/null)
H=(-H "Authorization: Bearer $TOKEN" -H "x-goog-user-project: $PROJECT" -H "Content-Type: application/json")
api() { curl -fsS --connect-timeout 10 --max-time 60 --retry 3 --retry-all-errors "${H[@]}" "$@"; }
step() { printf '\n== %s\n' "$*"; }

grant() { # grant <member> <role> on the bucket
  local pol
  pol=$(api "https://storage.googleapis.com/storage/v1/b/$GCS_BUCKET/iam")
  pol=$(printf '%s' "$pol" | python3 -c 'import json,sys
p=json.load(sys.stdin); m,r=sys.argv[1],sys.argv[2]
for b in p.setdefault("bindings",[]):
    if b["role"]==r:
        if m not in b["members"]: b["members"].append(m)
        break
else: p["bindings"].append({"role":r,"members":[m]})
print(json.dumps(p))' "$1" "$2")
  api -X PUT "https://storage.googleapis.com/storage/v1/b/$GCS_BUCKET/iam" -d "$pol" >/dev/null
}

step "Give the transfer service and Cloud SQL access to gs://$GCS_BUCKET"
STS_SA=$(api "https://storagetransfer.googleapis.com/v1/googleServiceAccounts/$PROJECT" | python3 -c 'import json,sys; print(json.load(sys.stdin)["accountEmail"])')
SQL_SA=$(api "https://sqladmin.googleapis.com/v1/projects/$PROJECT/instances/$INSTANCE" | python3 -c 'import json,sys; print(json.load(sys.stdin)["serviceAccountEmailAddress"])')
grant "serviceAccount:$STS_SA" roles/storage.legacyBucketWriter
grant "serviceAccount:$STS_SA" roles/storage.objectAdmin
grant "serviceAccount:$SQL_SA" roles/storage.objectAdmin
echo "transfer service: $STS_SA"
echo "Cloud SQL:        $SQL_SA"

if [ "${SKIP_TRANSFER:-0}" = "1" ]; then
  step "Storage Transfer Service: skipped (SKIP_TRANSFER=1, already copied)"
else
step "Storage Transfer Service: s3://$S3_BUCKET -> gs://$GCS_BUCKET (federated role, no access key)"
JOB=$(api -X POST "https://storagetransfer.googleapis.com/v1/transferJobs" -d "$(python3 -c 'import json,sys
print(json.dumps({"projectId":sys.argv[1],"status":"ENABLED","description":"hermes demo: S3 to Cloud Storage",
 "transferSpec":{"awsS3DataSource":{"bucketName":sys.argv[2],"roleArn":sys.argv[3]},"gcsDataSink":{"bucketName":sys.argv[4]}}}))' "$PROJECT" "$S3_BUCKET" "$ROLE_ARN" "$GCS_BUCKET")" |
  python3 -c 'import json,sys; print(json.load(sys.stdin)["name"])')
echo "job: $JOB"
OP=$(api -X POST "https://storagetransfer.googleapis.com/v1/$JOB:run" -d "{\"projectId\":\"$PROJECT\"}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["name"])')
for _ in $(seq 1 120); do
  R=$(api "https://storagetransfer.googleapis.com/v1/$OP")
  DONE=$(printf '%s' "$R" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("done",False))')
  [ "$DONE" = "True" ] && break
  sleep 5
done
printf '%s' "$R" | python3 -c 'import json,sys
r=json.load(sys.stdin); m=r.get("metadata",{}); c=m.get("counters",{})
print("status:", m.get("status"), "| objects copied:", c.get("objectsCopiedToSink","0"), "| bytes copied:", c.get("bytesCopiedToSink","0"))
if "error" in r or m.get("status")!="SUCCESS": print(json.dumps(r,indent=1)); sys.exit(1)'
fi

sql_op() { # wait for a Cloud SQL operation
  local op=$1 st
  for _ in $(seq 1 120); do
    st=$(api "https://sqladmin.googleapis.com/v1/projects/$PROJECT/operations/$op" | python3 -c 'import json,sys
o=json.load(sys.stdin); e=o.get("error")
print("ERROR "+json.dumps(e) if e else o["status"])')
    case $st in DONE) return 0 ;; ERROR*) echo "$st"; return 1 ;; esac
    sleep 5
  done
  return 1
}

step "Cloud SQL: import gs://$GCS_BUCKET/db/orders.sql into $INSTANCE/$DB"
OP=$(api -X POST "https://sqladmin.googleapis.com/v1/projects/$PROJECT/instances/$INSTANCE/import" \
  -d "{\"importContext\":{\"fileType\":\"SQL\",\"uri\":\"gs://$GCS_BUCKET/db/orders.sql\",\"database\":\"$DB\"}}" |
  python3 -c 'import json,sys; print(json.load(sys.stdin)["name"])')
sql_op "$OP" && echo "imported"

step "Check: query Cloud SQL and compare with what the app recorded on AWS"
Q="SELECT count(*) || ' orders, ' || sum(total_cents) || ' cents in total, ' || (SELECT count(*) FROM customers) || ' customers' FROM orders"
OP=$(api -X POST "https://sqladmin.googleapis.com/v1/projects/$PROJECT/instances/$INSTANCE/export" \
  -d "$(python3 -c 'import json,sys; print(json.dumps({"exportContext":{"fileType":"CSV","uri":"gs://"+sys.argv[1]+"/verify/target-check.csv","databases":[sys.argv[2]],"csvExportOptions":{"selectQuery":sys.argv[3]}}}))' "$GCS_BUCKET" "$DB" "$Q")" |
  python3 -c 'import json,sys; print(json.load(sys.stdin)["name"])')
sql_op "$OP"
SOURCE=$(api "https://storage.googleapis.com/storage/v1/b/$GCS_BUCKET/o/db%2Fsource-check.txt?alt=media" | tr -d '"\r' | sed 's/[[:space:]]*$//')
TARGET=$(api "https://storage.googleapis.com/storage/v1/b/$GCS_BUCKET/o/verify%2Ftarget-check.csv?alt=media" | tr -d '"\r' | sed 's/[[:space:]]*$//')
INVOICES=$(api "https://storage.googleapis.com/storage/v1/b/$GCS_BUCKET/o?prefix=invoices/" | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("items",[])))')
echo "AWS (RDS PostgreSQL): $SOURCE"
echo "Google Cloud (Cloud SQL): $TARGET"
echo "invoice files in Cloud Storage: $INVOICES"
if [ "$SOURCE" = "$TARGET" ]; then echo "MATCH"; else echo "MISMATCH"; exit 1; fi
