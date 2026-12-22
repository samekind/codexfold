#!/usr/bin/env bash
set -euo pipefail

# Build CodexFold for this Mac from source: the helper and the signed App that
# carries the FSKit module. Nothing is installed or started here.

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
source_fskit="$root/platform/darwin/fskit"
output="$root/dist/macos"
team="${CODEXFOLD_TEAM_ID:-}"
register=1

usage() {
  cat <<'EOF'
usage: build-macos.sh [--team TEAM_ID] [--output DIR] [--no-register]

Builds dist/macos/codexfold and dist/macos/CodexFoldFSKit.app, signed with your
own Apple Development certificate.

Apple lets only members of the paid Apple Developer Program sign an FSKit
module, and Xcode must be signed in to that account.

  --team TEAM_ID   Team to sign with. Found from your certificate when omitted.
  --output DIR     Where to put the result. Default: dist/macos
  --no-register    Use provisioning profiles already on this Mac. Without it,
                   Xcode may register this Mac and the App's identifiers with
                   your developer account.
EOF
}

die() {
  echo "build-macos: $*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --team) [[ $# -ge 2 ]] || die "--team needs a value"; team=$2; shift 2 ;;
    --output) [[ $# -ge 2 ]] || die "--output needs a value"; output=$2; shift 2 ;;
    --no-register) register=0; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; die "unknown option: $1" ;;
  esac
done

[[ "$(uname -s)" == Darwin ]] || die "this script needs macOS"
for command in go xcodebuild codesign security openssl plutil perl; do
  command -v "$command" >/dev/null 2>&1 || die "$command is not installed"
done

# One line per usable certificate: <SHA-1> <team>. Names stay unprinted.
signing_certificates() {
  local hash pem subject
  security find-identity -v -p codesigning | sed -n 's/^ *[0-9]*) \([0-9A-F]\{40\}\) "Apple Development: .*/\1/p' |
    while IFS= read -r hash; do
      pem=$(security find-certificate -a -Z -p | awk -v want="$hash" '
        /^SHA-1 hash:/ { found = ($3 == want) }
        found && /BEGIN CERTIFICATE/ { printing = 1 }
        found && printing { print }
        /END CERTIFICATE/ { if (found && printing) exit }')
      subject=$(printf '%s\n' "$pem" | openssl x509 -noout -subject -nameopt sep_multiline 2>/dev/null)
      printf '%s %s\n' "$hash" "$(printf '%s\n' "$subject" | sed -n 's/^ *OU *= *//p' | head -n 1)"
    done
}

certificates=$(signing_certificates)
[[ -n "$certificates" ]] || die "no Apple Development certificate found; add your account in Xcode > Settings > Accounts and create one"
if [[ -z "$team" ]]; then
  teams=$(printf '%s\n' "$certificates" | awk '{print $2}' | sort -u)
  [[ "$(printf '%s\n' "$teams" | wc -l | tr -d ' ')" == 1 ]] || die "certificates for several teams found; choose one with --team: ${teams//$'\n'/ }"
  team=$teams
fi
[[ "$team" =~ ^[A-Z0-9]{10}$ ]] || die "not an Apple team ID: $team"
identity=$(printf '%s\n' "$certificates" | awk -v team="$team" '$2 == team { print $1; exit }')
[[ -n "$identity" ]] || die "no Apple Development certificate for team $team"

# Apple binds an identifier to the team that registered it first, so every
# other team gets its own set derived from the team ID.
project_team=$(sed -n 's/^ *DEVELOPMENT_TEAM: *//p' "$source_fskit/project.yml")
project_app='vip.jstar.codexfold.fskitprofileprobe'
project_group='group.vip.jstar.codexfold'
if [[ "$team" == "$project_team" ]]; then
  app_id=$project_app
  group_id=$project_group
else
  suffix=$(printf '%s' "$team" | tr '[:upper:]' '[:lower:]')
  app_id="codexfold.$suffix"
  group_id="group.codexfold.$suffix"
fi

mkdir -p "$output"
output=$(cd "$output" && pwd -P)
build=$(mktemp -d "${TMPDIR:-/tmp}/codexfold-macos.XXXXXX")
trap 'rm -rf "$build"' EXIT

mkdir "$build/fskit"
(cd "$source_fskit" && tar -cf - --exclude ./build .) | tar -xf - -C "$build/fskit"
grep -rlE "$project_team|vip\.jstar\.codexfold" "$build/fskit" |
  while IFS= read -r file; do
    TEAM_FROM=$project_team TEAM_TO=$team APP_FROM=$project_app APP_TO=$app_id \
      GROUP_FROM=$project_group GROUP_TO=$group_id \
      perl -pi -e 's/\Q$ENV{TEAM_FROM}\E/$ENV{TEAM_TO}/g; s/\Q$ENV{APP_FROM}\E/$ENV{APP_TO}/g; s/\Q$ENV{GROUP_FROM}\E/$ENV{GROUP_TO}/g' "$file"
  done

version=$(tr -d '[:space:]' < "$root/VERSION")
if commit=$(git -C "$root" rev-parse --short HEAD 2>/dev/null); then
  version="$version+$commit"
fi
identity_package='github.com/samekind/codexfold/internal/service'
echo "Building $version for team $team"
(cd "$root" && CGO_ENABLED=1 go build -trimpath -o "$build/codexfold" -ldflags "-s -w \
  -X github.com/samekind/codexfold/internal/cli.Version=$version \
  -X $identity_package.FSKitHostBundleIdentifier=$app_id \
  -X $identity_package.FSKitModuleIdentifier=$app_id.module \
  -X $identity_package.FSKitAppGroupIdentifier=$group_id" ./cmd/codexfold) &
helper_build=$!

# An archive build never registers its output with LaunchServices, so a
# half-built module can not shadow an installed one.
provisioning=()
[[ $register == 0 ]] || provisioning=(-allowProvisioningUpdates -allowProvisioningDeviceRegistration)
if ! xcodebuild archive \
  -project "$build/fskit/CodexFoldFSKit.xcodeproj" \
  -scheme CodexFoldFSKit \
  -configuration Release \
  -destination 'generic/platform=macOS' \
  -archivePath "$build/CodexFold.xcarchive" \
  -derivedDataPath "$build/DerivedData" \
  ${provisioning[@]+"${provisioning[@]}"} \
  DEVELOPMENT_TEAM="$team" \
  >"$build/xcodebuild.log" 2>&1; then
  grep -E "error:|note:.*(profile|account|capabilit)" "$build/xcodebuild.log" | sort -u | head -n 20 >&2 || true
  cp "$build/xcodebuild.log" "$output/xcodebuild.log"
  die "the App did not build; full log: $output/xcodebuild.log"
fi

app="$build/CodexFold.xcarchive/Products/Applications/CodexFoldFSKit.app"
module="$app/Contents/Extensions/CodexFoldFSKitModule.appex"
[[ -d "$module" ]] || die "the built App has no FSKit module"
wait "$helper_build" || die "the helper did not build"
codesign --force --timestamp=none --sign "$identity" --identifier "$app_id.helper" "$build/codexfold" 2>/dev/null ||
  die "the helper could not be signed"
codesign --verify --deep --strict "$app" || die "the App signature is not valid"
entitlements=$(codesign -d --entitlements - --xml "$module" 2>/dev/null)
[[ "$entitlements" == *com.apple.developer.fskit.fsmodule* ]] ||
  die "the FSKit entitlement is missing; the team needs a paid Apple Developer Program membership"

rm -rf "$output/CodexFoldFSKit.app" "$output/codexfold" "$output/xcodebuild.log"
ditto "$app" "$output/CodexFoldFSKit.app"
ditto "$build/codexfold" "$output/codexfold"

cat <<EOF

Built:
  $output/codexfold
  $output/CodexFoldFSKit.app

Install and start it with:
  "$output/codexfold" fs service install --apply --frontend native-fskit --canonical-namespace \\
    --binary "\$HOME/Library/Application Support/CodexFold/codexfold" \\
    --binary-source "$output/codexfold" \\
    --fskit-app-source "$output/CodexFoldFSKit.app"
EOF
