# Use the LLM gateway from your tools

An iterion that runs the [LLM gateway](cloud-deployment.md#the-llm-gateway) lets you
call the models your organization pays for from any tool that takes an
OpenAI-compatible provider: opencode, an editor, a script. You need an account on that
iterion and a team that has a budget on the gateway. You never sign in to the gateway
itself: it only answers calls, with a key.

## Get your key

1. Open **Account → LLM gateway** in the studio (`/account?tab=gateway`). It shows what
   you may still spend in each of your teams. A team that is missing has no budget
   there, or its organization has none: ask one of the team's administrators.
2. Choose **New key**, write the tool it is for, and create it. The name is suggested
   and you may change it.
3. Copy the secret. It is shown once and kept nowhere: if you lose it, **Rotate** gives
   the key another one.

One key per tool: what each one spends is counted apart, and you can revoke one without
stopping the others. When the page says that the team does not let its members create
keys, one of its administrators creates yours.

## opencode

**Connect your tool**, on the same page and beside the secret, has these commands and
this file with your address and your models already in them. It is written for
opencode 2.

1. Save the key in a file that only you can read. Paste this in a terminal, then the
   key, then Enter:

   ```sh
   (umask 077; mkdir -p ~/.config/opencode; cd ~/.config/opencode && printf "Paste the key, then Enter: " && read -rs key && [ -n "$key" ] && rm -f llm-gateway.new && printf %s "$key" > llm-gateway.new && mv -f llm-gateway.new llm-gateway.key)
   ```

2. Put the configuration in `~/.config/opencode/opencode.json`. If the file exists, add
   `llm-gateway` to its `providers`:

   ```json
   {
     "$schema": "https://opencode.ai/config.json",
     "model": "llm-gateway/MODEL",
     "providers": {
       "llm-gateway": {
         "name": "LLM gateway",
         "package": "@opencode/ai/providers/openai-compatible",
         "settings": {
           "baseURL": "https://llm.example.org/v1",
           "apiKey": "{file:~/.config/opencode/llm-gateway.key}"
         },
         "models": {
           "MODEL": {
             "modelID": "MODEL",
             "capabilities": {"tools": true, "input": ["text"], "output": ["text"]},
             "limit": {"context": 256000, "output": 8192}
           }
         }
       }
     }
   }
   ```

3. Start `opencode`. The models of the gateway are in its list.

opencode gives its models tools to call, so it needs one that takes them. For another
key, or after a rotation, run the first command again: it replaces the file.

## Any other tool

Choose "OpenAI-compatible", or "custom provider", and give it three values:

| Setting | Value |
|---|---|
| Base URL | The address on the page, which ends in `/v1` |
| API key | Your key |
| Model | The exact name on the page |

The gateway answers `/v1/chat/completions` and `/v1/models`. A tool that only speaks
OpenAI's Responses API, or Anthropic's Messages API, cannot use it.

Give the tool the context and the output the page says for the model. The gateway holds
the most a call may cost before it leaves, so a tool that asks for a longer answer than
it needs is refused sooner.

## What you used

**What you used**, on the same page, shows the calls of your keys, their tokens and what
they cost, by key, model or day. It is counted every five minutes, while your budget is
exact at once. **Download CSV** opens in a spreadsheet.

## When a call is refused

The answer says why, and most tools show it:

| What it says | What to do |
|---|---|
| A budget has less left than the call may cost | It names the budget and when it starts again. For more, ask who decides it: an administrator of the team for yours or your key's, of the organization for the team's, of the platform for the organization's or the whole gateway's. A shorter answer costs less too |
| A budget is paused | It names it as well: ask the same person |
| A budget admits so many calls a minute, and they are used (429) | Wait until the time it says. A script that meets it often should slow down, or its budget needs a higher quota: ask the same person |
| A budget admits no call, or no web search (403) | Waiting changes nothing: ask the same person |
| The model is not one the key may call | Take a name from the page |
| The key is refused | It was revoked, it expired or it is mistyped: look at it on the page |
| The gateway cannot answer now | Try again a little later. The key is not at fault |

## For who administers a team

On the team's page, **LLM gateway**:

- **Members may create their own keys** lets each of them follow this page, and shows
  the link to send them.
- **Default quota of a new member** is what a member starts with when they get their
  first key. Without one, a single member can spend the whole budget of the team.
  Changing it moves nobody who has a budget already: change those one by one. It can
  bound a number of calls per minute too, which stops a script that loops.
- **New key** issues one for a member, a bot or a service, with limits of its own. For a
  member, prefer that they create it: nobody then has a secret to pass on.

**Usage**, on the same page, says who used what: by person, key, model or day, for this
month or any days of the last two years, on the screen or as a CSV file. The amounts are
before tax. When the provider did not say what a call used, it counts the most it could
cost, and the page says how much of the total that is. An organization and the platform
have the same page for all of theirs.

The names follow one convention, suggested and never imposed: `team/person/tool` for
somebody's key, `services/bot/team` or `services/service/team` for the others. Who uses
a key is recorded apart from its name.

The command line does the same but for what shows a secret:
`iterion remote gateway member-keys on --team ID` and
`iterion remote gateway member-limits --team ID --month 50 --calls-per-minute 60`,
`iterion remote gateway usage --team ID --by member,model`
([reference](cloud-cli.md)).
