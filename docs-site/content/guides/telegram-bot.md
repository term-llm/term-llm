---
title: "Telegram Bot"
weight: 8
description: "Run term-llm as a Telegram bot: create a bot, configure access control, and chat with your agent from any device."
kicker: "Messaging"
featured: true
next:
  label: Search
  url: /guides/search/
---

## What this gives you

The bot runs your agent and streams replies to messages sent from your phone or desktop. Conversations use the same session database as web and CLI interactions. Running `/reset` starts a new session for the chat without deleting the previous transcript. Recent messages can still carry over as context unless you start the bot with `--telegram-carryover-chars 0`.

## Step 1: Create a bot with BotFather

1. Open Telegram and start a chat with [@BotFather](https://t.me/BotFather)
2. Send `/newbot` and follow the prompts (name + username)
3. Copy the token BotFather gives you. It looks like `123456789:ABCdef...`

## Step 2: Configure the token

The fastest path is the setup wizard:

```bash
term-llm serve telegram --setup
```

This prompts for your token and at least one numeric user ID or `@username` (comma-separated if you enter more than one). It saves the token and replaces both allowlists under `serve.telegram` in `config.yaml` with the entries you provide. After saving, the same command starts the bot and stays running. You don't need to run a second command.

If you re-run `--setup` to rotate the token, re-enter every user who should retain access. To rotate just the token and keep the existing allowlist, edit only `serve.telegram.token` in `config.yaml`.

To configure manually, add to `~/.config/term-llm/config.yaml`:

```yaml
serve:
  telegram:
    token: "123456789:ABCdef..."
```

## Step 3: Restrict access manually

An allowlist is required: if both `allowed_user_ids` and `allowed_usernames` are empty, all incoming messages are rejected. Configure at least one user ID or username before starting the bot.

You can allowlist by **numeric user ID** (more stable) or by **username**:

```yaml
serve:
  telegram:
    token: "123456789:ABCdef..."
    allowed_user_ids:
      - 987654321
    allowed_usernames:
      - yourusername
```

To find your numeric user ID, forward a message from yourself to [@userinfobot](https://t.me/userinfobot).

Messages from non-allowlisted users are silently ignored and logged.

## Step 4: Start the bot

If you configured the bot manually or are starting it again later, run:

```bash
term-llm serve telegram
```

With an agent and yolo mode (auto-approve tool calls):

```bash
term-llm serve telegram --agent developer --yolo
```

Combined with the web UI on the same process:

```bash
term-llm serve telegram web
```

## Bot commands

| Command | What it does |
|---------|-------------|
| `/start` | Show welcome message and command list |
| `/help`  | Same as `/start` |
| `/reset` | Start a new session without deleting the previous transcript. Recent messages can carry over as context unless the bot was started with `--telegram-carryover-chars 0`. |
| `/status` | Show message count and last activity time for the current session |

## Configuration reference

All fields live under `serve.telegram` in `config.yaml`:

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `token` | string | — | Bot token from BotFather. Required. |
| `allowed_user_ids` | list of int | — | Numeric Telegram user IDs allowed to use the bot. |
| `allowed_usernames` | list of string | — | Telegram usernames allowed to use the bot (without `@`). |
| `idle_timeout` | int (minutes) | — | Currently overridden in CLI `serve` launches by `--session-ttl` (default `30m`). To set a two-hour idle timeout, use `term-llm serve telegram --session-ttl 2h`. |
| `interrupt_timeout` | int (seconds) | 3 | How long to wait for an in-flight response to stop after requesting cancellation. When the bot cancels a reply to handle a new request, it uses the greater of this value and 6 seconds as the timeout. This setting does not affect the grace period before the bot decides whether to interrupt. |

## CLI flags

```bash
term-llm serve telegram \
  --agent developer \
  --provider anthropic \
  --yolo \
  --telegram-carryover-chars 4000
```

`--telegram-carryover-chars` (default `4000`): when a session is reset via `/reset`, this many characters of the previous conversation are carried into the new session as context. Set to `0` to start completely fresh on each reset.

## Set default platforms in config

If you always run the same combination, set it in `config.yaml` so you can just run `term-llm serve`:

```yaml
serve:
  platforms:
    - telegram
    - web
```

`term-llm serve` with no arguments reads from `serve.platforms`.

## Related pages

- [Notifications](/guides/notifications/): send one-off Telegram messages via `term-llm notify`
- [Web UI and API](/guides/web-ui-and-api/): run the browser UI alongside the bot
- [Agents](/guides/agents/): configure which agent handles bot conversations
