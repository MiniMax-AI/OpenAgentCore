#!/usr/bin/env bash
# Installs a core the way a new user does and walks their first steps: sign up, connect a
# model, create an agent, send a message that runs a command in a sandbox, give an
# environment a package. Then removes it.
# The model is scripts/scripted-llm.mjs, so no key is needed.
#   scripts/install-smoke.sh <oac command> <core image> [docker|microsandbox|e2b] [sandbox image]
# MicroSandbox pulls the sandbox image from a registry, so a core image that exists only
# on this host needs a published one named as the fourth argument. e2b needs E2B_API_KEY
# in the environment and creates sandboxes in that account, which it removes again.
set -euo pipefail
oac=$1 image=$2 sandbox=${3:-docker} sandbox_image=${4:-}
home="$(mktemp -d)/core" port=18480 llm_port=18489
base="http://127.0.0.1:$port"
json=(-H 'content-type: application/json')

HOST=0.0.0.0 PORT=$llm_port node "$(dirname "$0")/scripted-llm.mjs" >/dev/null &
llm=$!
finish() {
  code=$?
  kill "$llm" 2>/dev/null || true
  if [[ -x "$home/oac" ]]; then
    [[ $code -eq 0 ]] || (cd "$home" && docker compose -p oac-core -f compose.yaml logs --tail 80 server) || true
    "$home/oac" uninstall --purge >/dev/null 2>&1 || true
  fi
  exit $code
}
trap finish EXIT

"$oac" install --install-dir "$home" --image "$image" --host 127.0.0.1 --web-port $port --sandbox "$sandbox"
if [[ -n "$sandbox_image" ]]; then
  sed -i "s|^OAC_SANDBOX_IMAGE=.*|OAC_SANDBOX_IMAGE=$sandbox_image|" "$home/.env"
  "$home/oac" apply
fi

echo "A new install asks its first visitor to sign up"
curl -fsS "$base/v1/console/bootstrap" | jq -e '.first_run == true and .allow_signup == true' >/dev/null
curl -fsS -o /dev/null "$base/ma/"
jar=$(mktemp)
curl -fsS -c "$jar" "$base/v1/console/signup" "${json[@]}" -d '{"email":"first@example.com","password":"password123"}' >/dev/null

echo "Sign-up is closed to the second visitor"
curl -fsS "$base/v1/console/bootstrap" | jq -e '.first_run == null and .allow_signup == false' >/dev/null
[[ "$(curl -s -o /dev/null -w '%{http_code}' "$base/v1/console/signup" "${json[@]}" -d '{"email":"second@example.com","password":"password123"}')" == 403 ]]

key=$(curl -fsS -b "$jar" "$base/v1/console/api_keys" "${json[@]}" -d '{"name":"smoke"}' | jq -er .api_key)
api() { curl -fsS "$base$1" -H "x-api-key: $key" "${@:2}"; }

echo "The sandbox dispatcher is online"
api /v1/cluster | jq -e --arg kind "$sandbox" '[.instances[] | select(.role == "dispatcher" and .status == "up" and .provider == $kind)] | length > 0' >/dev/null

echo "First message runs a command in a sandbox"
api /v1/model_configs "${json[@]}" -d '{"model_alias":"default","provider_type":"anthropic-messages","upstream_model":"scripted","base_url":"http://host.docker.internal:'$llm_port'","api_key":"none"}' >/dev/null
environment=$(api /v1/environments "${json[@]}" -d '{"name":"default","config":{"type":"cloud","networking":{"type":"unrestricted"}}}' | jq -er .id)
agent=$(api /v1/agents "${json[@]}" -d '{"name":"Assistant","model":{"id":"default"},"system":"You are a helpful assistant.","tools":[{"type":"agent_toolset_20260401"}]}' | jq -er .id)
session=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$agent"'","environment_id":"'"$environment"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `echo smoke-$((6*7))`"}]}]}' | jq -er .id)
# Waits for the session's nth reply and leaves its events in $events.
reply() {
  for _ in $(seq 1 "${3:-90}"); do
    events=$(api "/v1/sessions/$1/events?limit=100")
    if jq -e --argjson n "$2" '[.data[] | select(.type == "agent.message")] | length >= $n' <<<"$events" >/dev/null; then break; fi
    sleep 2
  done
  jq -r '.data[] | "  \(.type)  \(.content[0].text // "")"' <<<"$events"
}
# The first microVM also pulls its image.
reply "$session" 1 240
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("smoke-42"))' <<<"$events" >/dev/null
[[ "$sandbox" != docker || -n "$(docker ps -q --filter label=oac.scope=oac-core)" ]]
# The session reports the tokens the model said its requests used.
api "/v1/sessions/$session" | jq -e '.usage.input_tokens > 0 and .usage.output_tokens > 0' >/dev/null

say() { api "/v1/sessions/$1/events" "${json[@]}" -d '{"events":[{"type":"user.message","content":[{"type":"text","text":"'"$2"'"}]}]}' >/dev/null; }

echo "Files in /workspace survive a restart of the server"
say "$session" 'Run `echo kept-$((7*191)) > /workspace/keep.txt`'
reply "$session" 2 120
docker restart oac-core-server-1 >/dev/null
for _ in $(seq 1 60); do curl -fsS -o /dev/null "$base/readyz" && break; sleep 2; done
say "$session" 'Run `cat /workspace/keep.txt`'
reply "$session" 3 240
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("printed: kept-1337"))' <<<"$events" >/dev/null
# An E2B sandbox is paused and resumed, processes included, so there is nothing to say.
if [[ "$sandbox" == e2b ]]; then
  jq -e '[.data[] | select(.type == "system.message")] | length == 0' <<<"$events" >/dev/null
else
  jq -e '[.data[] | select(.type == "system.message") | .content[0].text] | any(contains("unchanged")) and (any(contains("is empty")) | not)' <<<"$events" >/dev/null
fi

echo "An environment's software is installed by a build, and its sessions have it"
cli() { OAC_API_URL=$base OAC_API_KEY=$key "$home/oac" "$@"; }
# Creates an environment with the packages in $2 and leaves its id in $env_id and its build in $build.
with_packages() {
  local made
  made=$(api /v1/environments "${json[@]}" -d '{"name":"'"$1"'","config":{"type":"cloud","networking":{"type":"unrestricted"},"packages":'"$2"'}}')
  env_id=$(jq -er .id <<<"$made") build=$(jq -er .latest_build_id <<<"$made")
}
# Starts a session in $env_id whose first message is $1 and leaves its id in $asked.
ask() { asked=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$agent"'","environment_id":"'"$env_id"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"'"$1"'"}]}]}' | jq -er .id); }
with_packages tools '{"npm":["semver@7.6.3"]}'
built=$(cli environments builds logs "$env_id" "$build" --follow)
echo "$built"
grep -Eq 'npm +semver +7\.6\.3' <<<"$built"
api "/v1/environments/$env_id" | jq -e --arg build "$build" '.active_build_id == $build' >/dev/null
ask 'Run `semver -i minor 1.2.3`'
reply "$asked" 1 240
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("printed: 1.3.0"))' <<<"$events" >/dev/null
if [[ "$sandbox" == docker ]]; then
  echo "A second session starts from the same image: nothing is installed again"
  one=$asked
  ask 'Run `semver -i major 1.2.3`'
  reply "$asked" 1 120
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("printed: 2.0.0"))' <<<"$events" >/dev/null
  image_id=$(docker image ls -q --no-trunc --filter "label=oac.env_id=$env_id")
  [[ "$(wc -w <<<"$image_id")" == 1 ]]
  for s in "$one" "$asked"; do
    [[ "$(docker inspect -f '{{.Image}}' "$(docker ps -q --filter "label=oac.session_id=$s")")" == "$image_id" ]]
  done
  api "/v1/environments/$env_id/builds" | jq -e '.data | length == 1' >/dev/null
fi

echo "A package that cannot be installed fails the build with the reason, and a session is told"
# pip is installed before npm, so this build gets one step further than the one above and
# leaves that step behind: on Docker, a layer no image is tagged with.
with_packages broken '{"pip":["cowsay==6.1"],"npm":["semver@999.999.999"]}'
if cli environments builds logs "$env_id" "$build" --follow; then exit 1; fi
api "/v1/environments/$env_id/builds/$build" | jq -e '.status == "error" and .status_reason.step == "packages.npm" and (.status_reason.message | contains("semver@999.999.999"))' >/dev/null
api "/v1/environments/$env_id" | jq -e '.active_build_id == null' >/dev/null
ask 'Run `semver 1.2.3`'
reply "$asked" 1 60
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("software failed: packages.npm"))' <<<"$events" >/dev/null

if [[ "$sandbox" != docker ]]; then
  echo "A sandbox with unrestricted networking reaches the internet"
  say "$session" 'Run `curl -sS -o /dev/null -m 15 -w open-%{http_code} https://example.com 2>&1`'
  reply "$session" 4 120
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("open-200"))' <<<"$events" >/dev/null

  first=$session
  echo "A limited environment reaches its allowed host and nothing else"
  limited=$(api /v1/environments "${json[@]}" -d '{"name":"limited","config":{"type":"cloud","networking":{"type":"limited","allowed_hosts":["example.com","*.iana.org"]}}}' | jq -er .id)
  session=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$agent"'","environment_id":"'"$limited"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `curl -sS -o /dev/null -m 15 -w plain-%{http_code} http://example.com 2>&1; curl -sS -o /dev/null -m 15 -w _allowed-%{http_code} https://example.com 2>&1; curl -sS -o /dev/null -m 15 -w _other-%{http_code} https://www.wikipedia.org 2>&1`"}]}]}' | jq -er .id)
  reply "$session" 1 120
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("plain-200") and contains("_allowed-200") and contains("_other-000"))' <<<"$events" >/dev/null
  if [[ "$sandbox" == microsandbox ]]; then
    echo "A *.host entry allows the names below it and not the name itself"
    say "$session" 'Run `curl -sS -o /dev/null -m 15 -w below-%{http_code} https://www.iana.org 2>&1; curl -sS -o /dev/null -m 15 -w _itself-%{http_code} https://iana.org 2>&1`'
    reply "$session" 2 120
    jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("below-200") and contains("_itself-000"))' <<<"$events" >/dev/null
  fi

  echo "Switched to Docker, the session continues at once with an empty workspace and is told"
  sed -i -e 's|^OAC_SANDBOX=.*|OAC_SANDBOX=docker|' -e 's|^OAC_SANDBOX_IMAGE=.*|OAC_SANDBOX_IMAGE=|' "$home/.env"
  applied=$("$home/oac" apply 2>&1)
  echo "$applied"
  grep -q 'oac prune' <<<"$applied"
  say "$first" 'Run `cat /workspace/keep.txt 2>/dev/null; echo after-switch`'
  reply "$first" 5 120
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("printed: after-switch"))' <<<"$events" >/dev/null
  jq -e '[.data[] | select(.type == "system.message") | .content[0].text | select(contains("/workspace is empty"))] | length == 1' <<<"$events" >/dev/null
  api /v1/cluster | jq -e '[.instances[] | select(.role == "dispatcher" and .status == "up") | .provider] == ["docker"]' >/dev/null

  echo "The old kind's files stay until oac prune"
  [[ "$sandbox" != microsandbox || -n "$(docker volume ls -q --filter name='^oac-core_msb$')" ]]
  pruned=$("$home/oac" prune)
  echo "$pruned"
  grep -q '^Deleted the workspaces' <<<"$pruned"
  grep -q '^Nothing to delete' <<<"$("$home/oac" prune)"
fi

echo "The Feishu plugin runs beside the server once it is turned on, and is reached through it"
[[ "$(curl -s -o /dev/null -w '%{http_code}' "$base/v1/plugins/feishu/bots" -H "x-api-key: $key")" == 404 ]]
"$home/oac" plugin enable feishu
api /v1/plugins | jq -e '.data == [{"name":"feishu"}]' >/dev/null
api /v1/plugins/feishu/bots | jq -e '.data == []' >/dev/null
[[ "$(curl -s -o /dev/null -w '%{http_code}' "$base/v1/plugins/feishu/bots")" == 401 ]]
OAC_API_URL=$base OAC_API_KEY=$key "$home/oac" feishu ls
"$home/oac" plugin ls | grep -q '^feishu *on '
"$home/oac" plugin disable feishu
[[ "$(curl -s -o /dev/null -w '%{http_code}' "$base/v1/plugins/feishu/bots" -H "x-api-key: $key")" == 404 ]]
[[ -z "$(docker ps -aq --filter name=oac-core-feishu)" ]]

echo "Uninstall with --purge leaves nothing"
"$home/oac" uninstall --purge >/dev/null
[[ -z "$(docker ps -aq --filter label=com.docker.compose.project=oac-core)$(docker ps -aq --filter label=oac.scope=oac-core)$(docker volume ls -q --filter name='^oac-core_')$(docker volume ls -q --filter label=oac.scope=oac-core)$(docker image ls -a -q --filter label=oac.scope=oac-core)" ]]
[[ ! -e "$home" ]]
echo "install smoke passed"
