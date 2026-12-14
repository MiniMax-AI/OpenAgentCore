#!/usr/bin/env bash
# Installs a core the way a new user does and walks their first steps: sign up, connect a
# model, create an agent, send a message that runs a command in a sandbox. Then removes it.
# The model is the scripted one in scripts/g4, so no key is needed.
#   scripts/install-smoke.sh <oac command> <core image>
set -euo pipefail
oac=$1 image=$2
home="$(mktemp -d)/core" port=18480 llm_port=18489
base="http://127.0.0.1:$port"
json=(-H 'content-type: application/json')

HOST=0.0.0.0 PORT=$llm_port node "$(dirname "$0")/g4/scripted-llm.mjs" >/dev/null &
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

"$oac" install --install-dir "$home" --image "$image" --host 127.0.0.1 --web-port $port --sandbox docker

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
api /v1/cluster | jq -e '[.instances[] | select(.role == "dispatcher" and .status == "up")] | length > 0' >/dev/null

echo "First message runs a command in a sandbox"
api /v1/model_configs "${json[@]}" -d '{"model_alias":"default","provider_type":"anthropic-messages","upstream_model":"scripted","base_url":"http://host.docker.internal:'$llm_port'","api_key":"none"}' >/dev/null
environment=$(api /v1/environments "${json[@]}" -d '{"name":"default","config":{"type":"cloud","networking":{"type":"unrestricted"}}}' | jq -er .id)
agent=$(api /v1/agents "${json[@]}" -d '{"name":"Assistant","model":{"id":"default"},"system":"You are a helpful assistant.","tools":[{"type":"agent_toolset_20260401"}]}' | jq -er .id)
session=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$agent"'","environment_id":"'"$environment"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `echo smoke-$((6*7))`"}]}]}' | jq -er .id)
for _ in $(seq 1 90); do
  events=$(api "/v1/sessions/$session/events?limit=100")
  if jq -e '[.data[] | select(.type == "agent.message")] | length > 0' <<<"$events" >/dev/null; then break; fi
  sleep 2
done
jq -r '.data[] | "  \(.type)  \(.content[0].text // "")"' <<<"$events"
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("smoke-42"))' <<<"$events" >/dev/null
[[ -n "$(docker ps -q --filter label=oac.scope=oac-core)" ]]

echo "Uninstall with --purge leaves nothing"
"$home/oac" uninstall --purge >/dev/null
[[ -z "$(docker ps -aq --filter label=com.docker.compose.project=oac-core)$(docker ps -aq --filter label=oac.scope=oac-core)$(docker volume ls -q --filter name='^oac-core_')$(docker volume ls -q --filter label=oac.scope=oac-core)" ]]
[[ ! -e "$home" ]]
echo "install smoke passed"
