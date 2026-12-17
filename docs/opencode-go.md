# OpenCode Go

English | [日本語](ja/opencode-go.md)

Use `/login` → **OpenCode Go** to save or replace the subscription key in a masked field. Keep it out of chat and command arguments. Select the connection and a model in `/model`. [Other compatible services](connections.md) have their own named connections and destinations.

## CLI key management

For a source build, run this from the repository root after `make build`. For a kit, set `AUTH` to the full path of its bundled `unreal-agent-auth` and use the credential directory for that installation. Bash reads the key without echoing it. No clipboard utility is needed.

```bash
AUTH=./bin/unreal-agent-auth
STORE="${XDG_STATE_HOME:-$HOME/.local/state}/unreal-agent/credentials"
(
  read -rs -p 'OpenCode Go key: ' KEY || exit 1
  printf '\n'
  printf %s "$KEY" | "$AUTH" login --store "$STORE" --provider opencode-go --id primary --key-stdin
)
```

On macOS you can instead pipe `pbpaste` to the same login command. In Unreal, run `/model refresh` after an external key change. To remove this key from the selected store, use `"$AUTH" logout --store "$STORE" --provider opencode-go --id primary`.

## Roles

Use [orchestration settings](orchestration.md) to assign candidates by purpose. The Session shell also supports built-in role defaults. This example changes the worker role for subsequent starts. Substitute a model available in your catalog.

```sh
unreal-agent subagent model show
unreal-agent subagent model set --role worker --provider opencode-go --model deepseek-v4.1-flash
unreal-agent subagent model show --role worker
```

The roles are `lead`, `worker`, `collector` and `all`. A worker selection covers the worker templates. A supplied `--effort` must be supported. With effort omitted, the lead and worker-max take the highest supported effort and worker-low and collector take the lowest. Other worker templates use their own effort when available, then the default or the nearest lower level. Models without effort skip that choice.

Existing children keep their launch settings. The common launcher shares the initial `subagent-model.json` across workspaces. A Session keeps its own saved choices. See [providers](providers.md) for scope and `--all-sessions`. Setting a role alone does not approve automatic alternatives.

## Model discovery and limits

- The build’s [offered list](../harness/llm/clients/opencodego/client.go) is filtered against `https://opencode.ai/inference/go/v1/models`. The public catalog request sends no key. Its intersection with the build can change. [Disabled builds](distribution.md#distribution-builds-without-opencode-go) exclude this connection.
- Inference uses `https://opencode.ai/inference/go/openai/v1/responses` and includes a per-Session `x-opencode-session` hash. The Go adapter rejects redirects and routes outside the Go path, including Zen.
- Review Extra Usage settings with the provider. Overages can cost extra. See [billing fields](opencode-go-billing.md). When available, `/usage` shows the remaining rolling, weekly and monthly allowances. See **Subscription usage** in `/analyze` for observation and reset times. Unknown and expired observations do not establish the current balance.
- A temporary rate limit can be retried. A quota rejection may lead to a wait for reset. Automatic resumption on another model is limited to [explicitly approved alternatives and eligible failures](orchestration.md).

## Verification

Use the offline model-catalog, streaming, permission and retry tests. Live probes require separate opt-in and consume provider quota. The [earlier connection survey, test procedures and unresolved observations](https://github.com/TomyFovos/unreal-agent/blob/19cf5468c70d63188bbb064242377eb31a2a62b1/docs/opencode-go.md) describe a past build. Check the current model picker for availability.
