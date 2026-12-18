#!/usr/bin/env bash
# Installs a core the way a new user does and walks their first steps: sign up, connect a
# model, create an agent, send a message that runs a command in a sandbox, give an
# environment a package, a setup script, variables and memory, save an agent and an
# environment as a template and use it, give an agent a vault secret, and run the test
# harness from a manifest of its own, then from the copy the core keeps of it. Then removes
# it.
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
  kill "$llm" ${echo_pid:-} 2>/dev/null || true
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

# Only when the sandbox runs the image under test: the MicroSandbox job's VMs run an older release.
if [[ -z "$sandbox_image" ]]; then
  echo "The sandbox image carries ripgrep and bash, which the mcode engine runs its grep, glob and bash through"
  tools_session=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$agent"'","environment_id":"'"$environment"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `rg --version | head -1; bash -c true && echo rgbash-ok`"}]}]}' | jq -er .id)
  reply "$tools_session" 1 240
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("ripgrep") and contains("rgbash-ok"))' <<<"$events" >/dev/null

  echo "The mcode engine runs a command in the session sandbox through its operations channel"
  mcode_agent=$(api /v1/agents "${json[@]}" -d '{"name":"mcode","model":{"id":"default"},"harness":{"id":"mcode"},"system":"You are a coding agent. Use the tools.","tools":[{"type":"agent_toolset_20260401"}]}' | jq -er .id)
  mcode_session=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$mcode_agent"'","environment_id":"'"$environment"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `printf MCODESMOKE > notes.txt && sed -i s/MCODESMOKE/MCODEEDITED/ notes.txt && cat notes.txt && rg -l MCODEEDITED . && echo mcode-tools-ok`"}]}]}' | jq -er .id)
  reply "$mcode_session" 1 300
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("MCODEEDITED")) and any(contains("mcode-tools-ok"))' <<<"$events" >/dev/null
  api "/v1/sessions/$mcode_session" | jq -e '.harness.id == "mcode"' >/dev/null

  echo "The mcode engine's skills reach the model, and the dispatcher mounts their files"
  skills_dir=$(mktemp -d)
  mkdir -p "$skills_dir/smoke-skill"
  printf -- '---\nname: smoke-skill\ndescription: a smoke skill\n---\nFollow the template.\n' >"$skills_dir/smoke-skill/SKILL.md"
  printf 'SKILLMOUNTOK\n' >"$skills_dir/smoke-skill/notes2.md"
  skill_id=$(api /v1/skills -F "files[]=@$skills_dir/smoke-skill/SKILL.md;filename=smoke-skill/SKILL.md" -F "files[]=@$skills_dir/smoke-skill/notes2.md;filename=smoke-skill/notes2.md" | jq -er .id)
  skill_agent=$(api /v1/agents "${json[@]}" -d '{"name":"mcode-skill","model":{"id":"default"},"harness":{"id":"mcode"},"system":"You are a coding agent. Use the tools.","tools":[{"type":"agent_toolset_20260401"}],"skills":[{"type":"custom","skill_id":"'"$skill_id"'"}]}' | jq -er .id)
  skill_session=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$skill_agent"'","environment_id":"'"$environment"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `cat /mnt/session/skills/smoke-skill/notes2.md`"}]}]}' | jq -er .id)
  reply "$skill_session" 1 300
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("SKILLMOUNTOK"))' <<<"$events" >/dev/null
fi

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

if [[ "$sandbox" == docker ]]; then
  echo "oac migrate export stops the core and sends the tables, the data directory and the files the session wrote"
  stream=$(mktemp)
  "$home/oac" migrate export >"$stream" 2>"$stream.err"
  cat "$stream.err"
  if grep -qF "$(sed -n 's/^OAC_MASTER_KEY=//p' "$home/.env")" "$stream.err"; then exit 1; fi
  [[ -z "$(docker ps -q --filter label=com.docker.compose.project=oac-core --filter label=com.docker.compose.service=server)$(docker ps -q --filter label=oac.scope=oac-core)" ]]
  entries=$(tar -tf "$stream")
  [[ "$(head -1 <<<"$entries")" == settings.env && "$(tail -1 <<<"$entries")" == end ]]
  grep -q '^db/events/' <<<"$entries"
  grep -qx data.sums <<<"$entries"
  tar -xOf "$stream" manifest.json | jq -e --arg s "$session" '.workspaces | index($s) != null' >/dev/null
  tar -xOf "$stream" "workspaces/$session.sums" | jq -e --arg kept " $(printf 'kept-1337\n' | sha256sum | cut -d' ' -f1)" '.["keep.txt"] | endswith($kept)' >/dev/null
  # A Docker install cannot take the files of sessions; it says so before writing anything.
  cp "$home/.env" "$stream.env"
  if "$home/oac" migrate import <"$stream" 2>"$stream.err"; then exit 1; fi
  grep -q "only an install with OAC_SANDBOX=e2b" "$stream.err"
  cmp -s "$home/.env" "$stream.env"
  "$home/oac" apply >/dev/null
  say "$session" 'Run `cat /workspace/keep.txt`'
  reply "$session" 4 240
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text | select(contains("printed: kept-1337"))] | length == 2' <<<"$events" >/dev/null
  rm -f "$stream" "$stream".*
fi

echo "An environment's software is installed by a build, and its sessions have it"
cli() { OAC_API_URL=$base OAC_API_KEY=$key "$home/oac" "$@"; }
# Creates an environment with the packages in $2 and leaves its id in $env_id and its build in $build.
with_packages() {
  local made
  made=$(api /v1/environments "${json[@]}" -d '{"name":"'"$1"'","config":{"type":"cloud","networking":{"type":"unrestricted"},"packages":'"$2"'}}')
  env_id=$(jq -er .id <<<"$made") build=$(jq -er .latest_build_id <<<"$made")
}
# Starts a session in $env_id whose first message is $1 and leaves its id in $asked. $2 is
# more of the request, as JSON members that each end in a comma.
ask() { asked=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$agent"'","environment_id":"'"$env_id"'",'"${2:-}"'"initial_events":[{"type":"user.message","content":[{"type":"text","text":"'"$1"'"}]}]}' | jq -er .id); }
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

echo "A template saved from that agent and environment makes a copy that has the software too"
cli templates create -f name=Tools --agent "$agent" --environment "$env_id" >/dev/null
made=$(cli templates use Tools --name tools-copy --json)
first_agent=$agent agent=$(jq -er .agent.id <<<"$made") env_id=$(jq -er .environment.id <<<"$made")
cli environments builds logs "$env_id" "$(jq -er .build.id <<<"$made")" --follow >/dev/null
ask 'Run `semver -i patch 1.2.3`'
reply "$asked" 1 240
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("printed: 1.2.4"))' <<<"$events" >/dev/null
agent=$first_agent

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

echo "An environment's setup script runs in a new sandbox, with the session's credentials"
vault=$(api /v1/vaults "${json[@]}" -d '{"display_name":"smoke"}' | jq -er .id)
api "/v1/vaults/$vault/credentials" "${json[@]}" -d '{"auth":{"type":"environment_variable","secret_name":"SMOKE_APP_ID","value":"app-41"}}' >/dev/null
env_id=$(api /v1/environments "${json[@]}" -d '{"name":"signed-in","config":{"type":"cloud","networking":{"type":"unrestricted"},"setup":"echo signed-in-as-$SMOKE_APP_ID > $HOME/.smoke"}}' | jq -er .id)
ask 'Run `cat $HOME/.smoke`' '"vault_ids":["'"$vault"'"],'
reply "$asked" 1 120
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("printed: signed-in-as-app-41"))' <<<"$events" >/dev/null

echo "An environment's variables reach the setup script and commands, a vault's value wins, and the sandbox has the environment's memory"
refused() { [[ "$(curl -s -o /dev/null -w '%{http_code}' "$base/v1/environments" -H "x-api-key: $key" "${json[@]}" -d '{"name":"refused","config":'"$1"'}')" == 400 ]]; }
refused '{"env":{"HOME":"/srv"}}'
# An install gives a sandbox at most 1 CPU and 1024 MiB until its operator sets more.
refused '{"resources":{"cpus":2}}'
config='"env":{"SMOKE_REGION":"cn-north","SMOKE_APP_ID":"from-the-environment"},"setup":"echo setup-saw-$SMOKE_REGION > $HOME/.region"'
case "$sandbox" in
  docker) config+=',"resources":{"memory_mib":512}' limits='cat /sys/fs/cgroup/memory.max' ;;
  microsandbox) config+=',"resources":{"memory_mib":512}' limits='grep MemTotal /proc/meminfo' ;;
  *) limits=true ;;
esac
env_id=$(api /v1/environments "${json[@]}" -d '{"name":"sized","config":{"type":"cloud","networking":{"type":"unrestricted"},'"$config"'}}' | jq -er .id)
ask 'Run `cat $HOME/.region; echo $SMOKE_REGION $SMOKE_APP_ID; '"$limits"'`' '"vault_ids":["'"$vault"'"],'
reply "$asked" 1 240
printed=$(jq -r '[.data[] | select(.type == "agent.message") | .content[0].text] | last' <<<"$events")
grep -q 'printed: setup-saw-cn-north' <<<"$printed"
grep -qx 'cn-north app-41' <<<"$printed"
if [[ "$sandbox" == docker ]]; then
  grep -qx 536870912 <<<"$printed"
elif [[ "$sandbox" == microsandbox ]]; then
  # The microVM reports a few MiB more or less than it was given; without the setting it has 1 GiB.
  kb=$(sed -n 's/^MemTotal: *\([0-9]*\) kB$/\1/p' <<<"$printed")
  (( kb > 393216 && kb < 655360 ))
fi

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

echo "A vault secret is put into requests to its host and never enters the Docker sandbox"
tls=$(mktemp -d) seen=$(mktemp) echo_port=18488 secret="smoke-secret-$RANDOM$RANDOM"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=host.docker.internal -addext subjectAltName=DNS:host.docker.internal -keyout "$tls/key.pem" -out "$tls/cert.pem" 2>/dev/null
chmod 644 "$tls/cert.pem"
# The host the secret is for. It writes down the header it was sent.
node -e 'const fs = require("fs"), [dir, seen, port] = process.argv.slice(1);
require("https").createServer({ key: fs.readFileSync(dir + "/key.pem"), cert: fs.readFileSync(dir + "/cert.pem") }, (req, res) => {
  fs.appendFileSync(seen, req.headers["x-smoke"] + "\n");
  res.end("echo-ok");
}).listen(port, "0.0.0.0");' "$tls" "$seen" "$echo_port" &
echo_pid=$!
# That host is this machine: a private address, with a certificate of its own. The server's
# proxy is told it may connect there and trust it.
printf 'services:\n  server:\n    environment:\n      OAC_EGRESS_ALLOW_PRIVATE: "true"\n      SSL_CERT_DIR: /smoke\n    volumes:\n      - %s:/smoke/cert.pem:ro\n' "$tls/cert.pem" >"$tls/override.yaml"
(cd "$home" && docker compose -p oac-core -f compose.yaml -f "$tls/override.yaml" up -d server >/dev/null 2>&1)
for _ in $(seq 1 60); do curl -fsS -o /dev/null "$base/readyz" && break; sleep 2; done
api "/v1/vaults/$vault/credentials" "${json[@]}" -d '{"auth":{"type":"environment_variable","secret_name":"SMOKE_TOKEN","secret_value":"'"$secret"'","networking":{"type":"limited","allowed_hosts":["host.docker.internal"]}}}' >/dev/null
keeper=$(api /v1/agents "${json[@]}" -d '{"name":"Keeper","model":{"id":"default"},"tools":[{"type":"agent_toolset_20260401"}],"vault_ids":["'"$vault"'"]}' | jq -er .id)
kept=$(api /v1/sessions "${json[@]}" -d '{"agent":"'"$keeper"'","environment_id":"'"$environment"'","initial_events":[{"type":"user.message","content":[{"type":"text","text":"Run `curl -sS -m 20 https://host.docker.internal:'$echo_port' -H \"x-smoke: $SMOKE_TOKEN\"; echo \" holds $SMOKE_TOKEN\"`"}]}]}' | jq -er .id)
reply "$kept" 1 120
grep -qx "$secret" "$seen"
jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(contains("echo-ok") and contains("holds [REDACTED_SECRET:SMOKE_TOKEN]"))' <<<"$events" >/dev/null
if grep -q "$secret" <<<"$events"; then exit 1; fi
api "/v1/vaults/$vault/audit" | jq -e --arg s "$kept" '[.data[] | select(.action == "deliver" and .session_id == $s)] | length > 0' >/dev/null

if [[ "$sandbox" == docker ]]; then
  echo "A core whose manifest lists only the test harness runs an approved command in a sandbox"
  harnesses=$(mktemp -d)
  mkdir "$harnesses/fake"
  (cd "$(dirname "$0")/.." && CGO_ENABLED=0 go build -o "$harnesses/fake/fake-harness" ./cmd/fake-harness)
  docker cp oac-core-server-1:/opt/oac/harnesses/builtin/dist/worker.bundle.mjs "$harnesses/fake/worker.mjs"
  echo '{"harnesses":[{"id":"fake-harness","version":"1","dir":"fake","driver":{"command":["fake-harness"]},"worker":"worker.mjs","protocol":1,"capabilities":[],"model_protocols":["anthropic-messages"]}]}' >"$harnesses/harnesses.json"
  chmod -R a+rX "$harnesses"
  docker run --rm --user "$(id -u):$(id -g)" -v "$harnesses:/h" "$image" oac-server -seal-harness-manifest /h/harnesses.json
  printf 'services:\n  server:\n    environment:\n      OAC_HARNESS_MANIFEST: /harnesses/harnesses.json\n      OAC_DEFAULT_HARNESS: fake-harness\n    volumes:\n      - %s:/harnesses:ro\n' "$harnesses" >"$harnesses/override.yaml"
  (cd "$home" && docker compose -p oac-core -f compose.yaml -f "$harnesses/override.yaml" up -d server >/dev/null 2>&1)
  for _ in $(seq 1 60); do curl -fsS -o /dev/null "$base/readyz" && break; sleep 2; done
  api /v1/harnesses | jq -e '[.data[] | "\(.id)@\(.version) \(.status)"] == ["fake-harness@1 available"] and .default_harness.status == "available"' >/dev/null
  env_id=$environment
  ask '[directive:sandbox_ask]'
  for _ in $(seq 1 60); do
    call=$(api "/v1/sessions/$asked/events?limit=100" | jq -r '[.data[] | select(.type == "agent.tool_use")][0].id // empty')
    [[ -n "$call" ]] && break
    sleep 1
  done
  api "/v1/sessions/$asked/events" "${json[@]}" -d '{"events":[{"type":"user.tool_confirmation","tool_use_id":"'"$call"'","result":"allow"}]}' >/dev/null
  reply "$asked" 1 120
  jq -e '[.data[] | select(.type == "agent.tool_result") | .content[0].text] | any(startswith("hi"))' <<<"$events" >/dev/null
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(. == "sandbox ask completed")' <<<"$events" >/dev/null
  [[ -n "$(docker ps -q --filter "label=oac.session_id=$asked")" ]]
  "$home/oac" apply >/dev/null
  echo "Back on its own manifest, the core runs that session with the copy of the test harness it kept"
  n=$(jq '[.data[] | select(.type == "agent.message")] | length' <<<"$events")
  api "/v1/sessions/$asked/events" "${json[@]}" -d '{"events":[{"type":"user.message","content":[{"type":"text","text":"still here"}]}]}' >/dev/null
  reply "$asked" $((n + 1)) 60
  jq -e '[.data[] | select(.type == "agent.message") | .content[0].text] | any(. == "fake-harness reply: still here")' <<<"$events" >/dev/null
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
