#!/usr/bin/env bash
# Installs a core the way a new user does and walks their first steps: sign up, connect a
# model, create an agent, send a message that runs a command in a sandbox. Then removes it.
# The model is scripts/scripted-llm.mjs, so no key is needed.
#   scripts/install-smoke.sh <oac command> <core image> [docker|microsandbox] [sandbox image]
# MicroSandbox pulls the sandbox image from a registry, so a core image that exists only
# on this host needs a published one named as the fourth argument.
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

if [[ "$sandbox" == microsandbox ]]; then
  echo "A microVM with unrestricted networking reaches the internet"
  api "/v1/sessions/$session/events" "${json[@]}" -d '{"events":[{"type":"user.message","content":[{"type":"text","text":"Run `cat /etc/resolv.conf | tr \"\\n\" \" \"; curl -sS -o /dev/null -m 15 -w open-%{http_code} https://example.com 2>&1`"}]}]}' >/dev/null
  reply "$session" 2 120
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("open-200"))' <<<"$events" >/dev/null

  echo "A limited environment reaches its allowed host and nothing else"
  limited=$(api /v1/environments "${json[@]}" -d '{"name":"limited","config":{"type":"cloud","networking":{"type":"limited","allowed_hosts":["example.com"]}}}' | jq -er .id)
  session=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$agent"'","environment_id":"'"$limited"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `getent ahosts example.com | head -4; curl -sS -o /dev/null -m 15 -w plain-%{http_code} http://example.com 2>&1; curl -4 -sv -o /dev/null -m 15 https://example.com 2>&1 | grep -E -i \"trying|connected|tls|ssl|error|alert\" | head -12; curl -sS -o /dev/null -m 15 -w allowed-%{http_code} https://example.com 2>&1; curl -sS -o /dev/null -m 15 -w _other-%{http_code} https://www.wikipedia.org 2>&1`"}]}]}' | jq -er .id)
  reply "$session" 1 120
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("allowed-200") and (contains("other-200") | not) and contains("_other-"))' <<<"$events" >/dev/null
fi

echo "Uninstall with --purge leaves nothing"
"$home/oac" uninstall --purge >/dev/null
[[ -z "$(docker ps -aq --filter label=com.docker.compose.project=oac-core)$(docker ps -aq --filter label=oac.scope=oac-core)$(docker volume ls -q --filter name='^oac-core_')$(docker volume ls -q --filter label=oac.scope=oac-core)" ]]
[[ ! -e "$home" ]]
echo "install smoke passed"
