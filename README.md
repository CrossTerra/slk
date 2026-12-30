# slk

Read Slack from the command line, and send messages. One small program, no dependencies, nothing kept on disk.

```sh
slk list                          # the conversations you're in
slk read '#ops' --since 1w        # a channel
slk read '@Dana Scully'           # a direct message
slk read https://acme.slack.com/archives/C012/p1766224800000100   # a thread
slk search 'from:@dana deploy'    # Slack's own search
slk export --since 2d             # what's new or edited everywhere, as JSON lines
slk send '@Dana Scully' 'On my way'       # a message, as you
slk send '#ops' < notes.txt       # the same, from a file
slk api conversations.info channel=C012   # any other read-only API method
```

Add `--json` for one JSON object per line, and use `jq` for the rest.

## Set up

Install it with `go install github.com/CrossTerra/slk@latest`, or build it with `go build -o ~/.local/bin/slk .`

It needs a Slack **user** token (`xoxp-`) in `SLACK_TOKEN`:

1. [Create the app](https://api.slack.com/apps?new_app=1&manifest_json=%7B%22display_information%22%3A%7B%22name%22%3A%22slk%22%2C%22description%22%3A%22Reads%20Slack%20from%20the%20command%20line%22%7D%2C%22oauth_config%22%3A%7B%22scopes%22%3A%7B%22user%22%3A%5B%22channels%3Ahistory%22%2C%22groups%3Ahistory%22%2C%22im%3Ahistory%22%2C%22mpim%3Ahistory%22%2C%22channels%3Aread%22%2C%22groups%3Aread%22%2C%22im%3Aread%22%2C%22mpim%3Aread%22%2C%22users%3Aread%22%2C%22search%3Aread%22%5D%7D%7D%7D) in your workspace. The link fills in its name and read-only permissions.
2. Install it to the workspace. An admin may have to approve it.
3. Copy the user token, under *OAuth & Permissions*.

The app gets only these scopes. Slack lists two of them under "Read and send DMs", but they can't send anything:

`channels:history` `groups:history` `im:history` `mpim:history` `channels:read` `groups:read` `im:read` `mpim:read` `users:read` `search:read`

### Sending

`slk send` uses a second token, `SLACK_SEND_TOKEN`, so that whatever only reads can go on holding a token that can't write. [Create a separate app](https://api.slack.com/apps?new_app=1&manifest_json=%7B%22display_information%22%3A%7B%22name%22%3A%22slk%20send%22%2C%22description%22%3A%22Sends%20Slack%20messages%20from%20the%20command%20line%22%7D%2C%22oauth_config%22%3A%7B%22scopes%22%3A%7B%22user%22%3A%5B%22chat%3Awrite%22%5D%7D%7D%7D) for it, whose only scope is `chat:write`, and install it in the same way. Adding `chat:write` to the first app would let its token write too.

`send` also needs `SLACK_TOKEN`, to find who or where you mean. Both tokens must be yours, in the same workspace: the message is posted as whoever owns the second.

### Keeping the tokens

Every program you start can read your exported variables. Set the token for the commands that need it, not in your shell profile. On a Mac, this keeps it in the Keychain:

```sh
security add-generic-password -s slk -a "$USER" -w     # asks for the token
SLACK_TOKEN=$(security find-generic-password -s slk -w) slk list
```

## How it behaves

- **Only `send` writes.** Nothing edits or deletes, and `slk api` refuses methods that aren't reads. Leaving write scopes off `SLACK_TOKEN` is what guarantees that the rest only reads.
- **It doesn't send twice.** It tries again when Slack says to slow down, because nothing was posted. After any other unclear failure it says the message may have been sent, and leaves it to you.
- **It sends your words as they are.** An `@name` or `<!channel>` in a message notifies nobody. Slack still formats `*bold*`, `_italic_` and `` `code` ``. Line breaks at the end are dropped. A link to a message, as the place to send to, replies in its thread. A message can be up to 4,000 characters, because Slack may split a longer one.
- **It keeps no state.** Ask for a window with `--since`, and ask again for overlap. Whoever stores the output removes the repeats.
- **It says what's missing.** `export` carries on past a conversation it can't read, names it on standard error and exits with a failure.
- **It waits** when Slack asks it to slow down.
- **App messages have their text.** Many apps leave a message's text empty and put it in attachments or blocks. slk includes it.

`export` finds new replies to threads that started in the last two weeks. `--threads 30d` looks back further. It doesn't report deleted messages.

## License

[MIT](LICENSE)
