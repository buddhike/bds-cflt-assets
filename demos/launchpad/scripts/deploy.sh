#!/usr/bin/env bash
#
# Builds Launchpad and deploys it as a CloudFormation stack.
#
#   scripts/deploy.sh --stack-prefix acme
#
# Options (all but the first are optional):
#   --stack-prefix PREFIX    Required. Starts the name of every stack the script makes, so
#                            several Launchpads can share an account: acme-launchpad and
#                            acme-launchpad-artifacts. Lower case letters, digits and
#                            hyphens, starting with a letter, at most 20 characters.
#   --artifact-bucket NAME   An existing S3 bucket for the Lambda code and the web build.
#                            Default: a bucket that the script creates in its own stack,
#                            <stack>-artifacts (see artifacts.yaml).
#   --stack NAME             Stack name after the prefix. Default: launchpad
#   --region REGION          Default: the AWS CLI's region.
#   --allowed-email-domains DOMAINS
#                            The email domains whose people may ask for access, comma
#                            separated: example.test,other.example.test. Each must match
#                            exactly, so a subdomain is not let in. There is no default and
#                            no domain is written in the repository, so the first deploy
#                            needs one. The environment variable
#                            LAUNCHPAD_ALLOWED_EMAIL_DOMAINS does the same, and the flag
#                            wins. A later deploy that gives neither keeps the value the
#                            stack has. An empty value ("") lets nobody but the admin sign in.
#   --param KEY=VALUE        Extra template parameter, repeatable. Example:
#                            --param DemosRef=launchpad --param DemosPath=launchpad-demos
#
# A GitHub token for a private repository is read from $GITHUB_TOKEN, not from an
# argument, so it does not show up in the process list.
#
# Needs: aws, go (1.26 or later), zip, npm, a shasum or sha256sum.

set -euo pipefail

stack=launchpad
prefix=
region=${AWS_REGION:-${AWS_DEFAULT_REGION:-}}
bucket=
params=()
domains=
domains_given=0

while [[ $# -gt 0 ]]; do
  case $1 in
    --artifact-bucket) bucket=$2; shift 2 ;;
    --stack-prefix) prefix=$2; shift 2 ;;
    --stack) stack=$2; shift 2 ;;
    --region) region=$2; shift 2 ;;
    --allowed-email-domains) domains=$2; domains_given=1; shift 2 ;;
    --param) params+=("$2"); shift 2 ;;
    -h|--help) sed -n '2,/^set -euo/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done
[[ -n $prefix ]] || { echo "--stack-prefix is required (see --help)" >&2; exit 2; }
[[ $prefix =~ ^[a-z][a-z0-9-]{0,19}$ ]] || { echo "--stack-prefix must be lower case letters, digits and hyphens, start with a letter, and have at most 20 characters" >&2; exit 2; }
stack=$prefix-$stack
# The name is part of the Lambda function names, which AWS limits to 64 characters.
(( ${#stack} <= 40 )) || { echo "stack name $stack is too long: at most 40 characters" >&2; exit 2; }
[[ -n $region ]] || region=$(aws configure get region || true)
[[ -n $region ]] || { echo "no region: pass --region or set one for the AWS CLI" >&2; exit 2; }
export AWS_DEFAULT_REGION=$region

# AllowedEmailDomains has no default. The flag wins, then the environment, then a --param. If none is given, a
# stack that already has a value keeps it: CloudFormation is told to use the previous value, as it is for every
# parameter this script does not set. Only a stack that has the parameter can do that, so say so now, before the
# long build, rather than at the end.
domains_param=0
for p in ${params[@]+"${params[@]}"}; do
  [[ $p != AllowedEmailDomains=* ]] || domains_param=1
done
if [[ $domains_given -eq 0 && -n ${LAUNCHPAD_ALLOWED_EMAIL_DOMAINS:-} ]]; then
  domains=$LAUNCHPAD_ALLOWED_EMAIL_DOMAINS
  domains_given=1
fi
if [[ $domains_given -eq 1 && $domains_param -eq 1 ]]; then
  echo "give the allowed email domains once: --allowed-email-domains or --param AllowedEmailDomains=..." >&2
  exit 2
fi
if [[ $domains_given -eq 0 && $domains_param -eq 0 ]]; then
  has_domains=$(aws cloudformation describe-stacks --stack-name "$stack" \
    --query "length(Stacks[0].Parameters[?ParameterKey=='AllowedEmailDomains'])" --output text 2>/dev/null || echo 0)
  if [[ $has_domains != 1 ]]; then
    echo "the allowed email domains are not set: the stack $stack has no value for them yet, or could not be read." >&2
    echo "Pass --allowed-email-domains example.test (or set LAUNCHPAD_ALLOWED_EMAIL_DOMAINS). Use \"\" to let nobody but the admin sign in." >&2
    exit 2
  fi
fi

root=$(cd "$(dirname "$0")/.." && pwd)
build=$root/build
sha() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -c1-16; }

# CloudFormation reads the code from S3 before it creates anything, so the bucket
# must exist before the Launchpad stack does. Make it in a small stack of its own.
if [[ -z $bucket ]]; then
  echo "==> Preparing the artifact bucket (stack $stack-artifacts)"
  aws cloudformation deploy \
    --template-file "$root/artifacts.yaml" \
    --stack-name "$stack-artifacts" \
    --tags launchpad:managed=true \
    --no-fail-on-empty-changeset >/dev/null
  bucket=$(aws cloudformation describe-stacks --stack-name "$stack-artifacts" \
    --query "Stacks[0].Outputs[?OutputKey=='BucketName'].OutputValue" --output text)
fi

# The three Lambda functions are Go programs on the provided.al2023 runtime, each
# built into a file called bootstrap. The zips are made the same way every time
# (a fixed file time, no extra attributes), so code that did not change keeps its
# key in S3 and CloudFormation leaves the function alone.
echo "==> Building the backend"
rm -rf "$build"
mkdir -p "$build"
for fn in api runner sitedeployer; do
  mkdir -p "$build/$fn"
  (cd "$root/backend" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -tags lambda.norpc -trimpath -ldflags='-s -w' -o "$build/$fn/bootstrap" "./cmd/$fn")
  chmod 755 "$build/$fn/bootstrap"
  touch -t 198001010000 "$build/$fn/bootstrap"
  (cd "$build/$fn" && zip -qX "../$fn.zip" bootstrap)
done

echo "==> Building the web app"
(cd "$root/frontend" && npm ci --no-audit --no-fund && npm run build)
(cd "$root/frontend/dist" && zip -qr "$build/frontend.zip" .)
frontend_key=launchpad/frontend-$(sha "$build/frontend.zip").zip
aws s3 cp --only-show-errors "$build/frontend.zip" "s3://$bucket/$frontend_key"

echo "==> Packaging"
aws cloudformation package \
  --template-file "$root/template.yaml" \
  --s3-bucket "$bucket" --s3-prefix launchpad \
  --output-template-file "$build/packaged.yaml" >/dev/null

overrides=(
  "FrontendArtifactBucket=$bucket"
  "FrontendArtifactKey=$frontend_key"
)
[[ -z ${GITHUB_TOKEN:-} ]] || overrides+=("GitHubToken=$GITHUB_TOKEN")
[[ $domains_given -eq 0 ]] || overrides+=("AllowedEmailDomains=$domains")
# bash 3.2 (macOS) calls an empty array unbound under `set -u`, hence the +.
[[ ${#params[@]} -eq 0 ]] || overrides+=("${params[@]}")

echo "==> Deploying stack $stack in $region"
aws cloudformation deploy \
  --template-file "$build/packaged.yaml" \
  --stack-name "$stack" \
  --capabilities CAPABILITY_IAM \
  --tags launchpad:managed=true \
  --no-fail-on-empty-changeset \
  --parameter-overrides "${overrides[@]}"

echo
aws cloudformation describe-stacks --stack-name "$stack" \
  --query 'Stacks[0].Outputs[].[OutputKey,OutputValue]' --output text
echo
secret=$(aws cloudformation describe-stacks --stack-name "$stack" \
  --query "Stacks[0].Outputs[?OutputKey=='SignInSecretArn'].OutputValue" --output text)
echo "The secrets are set from a file, not with --secret-string on the command line, because a"
echo "command line can be read by other users of the machine in its process list. Each file is"
echo "made private first and deleted after. Paste each block as it is."
echo
echo "Sign-in codes are texted to the number in the secret SignInSecretArn. It holds a"
echo "placeholder until you set it, and nobody can sign in before then. Use your number in E.164 form:"
echo
echo "umask 077"
echo "cat > number.txt <<'EOF'"
echo "+61400000000"
echo "EOF"
echo "aws secretsmanager put-secret-value --region $region --secret-id $secret --secret-string file://number.txt"
echo "rm number.txt"
echo
echo "While the SNS SMS sandbox is on, that number must be verified in SNS first"
echo "(console: End User Messaging > SMS sandbox, or ask AWS for production access)."
echo
smtp=$(aws cloudformation describe-stacks --stack-name "$stack" \
  --query "Stacks[0].Outputs[?OutputKey=='SmtpSecretArn'].OutputValue" --output text)
allowed=$(aws cloudformation describe-stacks --stack-name "$stack" \
  --query "Stacks[0].Parameters[?ParameterKey=='AllowedEmailDomains'].ParameterValue" --output text)
echo "People on these email domains may ask for access, and the admin approves each one:"
echo "  ${allowed:-none: only the admin can sign in}"
echo
echo "An approved person is emailed their sign-in code from a Gmail account, whose address and"
echo "app password are in the secret SmtpSecretArn. It holds a placeholder until you set it, and"
echo "until then an approved person who asks for a code is told it could not be sent. Use a Gmail"
echo "account that is only for this: an app password gives full access to the mailbox, not only"
echo "the right to send. Put in your Gmail address and a Google app password (not the account's"
echo "password):"
echo
echo "umask 077"
echo "cat > smtp.json <<'EOF'"
echo '{"username":"you@gmail.com","password":"abcd efgh ijkl mnop"}'
echo "EOF"
echo "aws secretsmanager put-secret-value --region $region --secret-id $smtp --secret-string file://smtp.json"
echo "rm smtp.json"
echo
echo "An app password needs 2-Step Verification on the Google account: create one under Security >"
echo "App passwords. Google shows it in groups with spaces. Paste it as shown. Gmail sends about 500"
echo "mails a day. The secret is read on each send, so a change needs no deploy."
