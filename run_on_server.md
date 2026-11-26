sudo apt update
sudo apt install -y git curl ca-certificates make build-essential openssl

# install nvm and node
# install goenv and and go version

node --version
npx --version
google-chrome --version
npx -y chrome-devtools-mcp@1.14.0 --version
make setup-browser

# make build
printf 'AGENT_API_TOKEN=%s\n' "$(openssl rand -hex 32)" > .env
source .env
make build

./bin/agent-server check-config --config configs/config.local.yaml
./bin/agent-server check-cli --config configs/config.local.yaml

# quick test of opencode
mkdir -p "$PWD/.data/worker-state/opencode-chrome-profile"

OPENCODE_CONFIG_CONTENT="$(sed \
  "s|{agent:browser_profile_dir}|$PWD/.data/worker-state/opencode-chrome-profile|g" \
  configs/opencode/browser.json)" \
opencode run --standalone \
  --model ollama-cloud/deepseek-v4.1-flash \
  'List the exact browser tools available to you. Then use those tools to open https://msaba.dev/blog/new-website and report its like count.'

# run
AGENT_API_TOKEN={val} ./bin/agent-server serve   --config configs/config.local.yaml   --log-format text

# run server and test API

curl -sS http://127.0.0.1:18080/sessions \
  -H "Authorization: Bearer $AGENT_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "provider": "opencode",
    "project": "general",
    "permission_profile": "browser",
    "prompt": "Tell me about post in https://msaba.dev/blog/new-website, how many likes it has. use browser to see and explore"
  }'


curl -sS http://127.0.0.1:18080/jobs/f02592b7-bb36-4fc7-ab6f-7f4e5f32bcd7 \
  -H "Authorization: Bearer $AGENT_API_TOKEN"



curl -sS http://127.0.0.1:18080/jobs/261cd0de-4e0c-401d-bd66-6b1585f22226/result \
  -H "Authorization: Bearer $AGENT_API_TOKEN"