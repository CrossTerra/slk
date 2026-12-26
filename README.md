# slk

Read Slack from the command line. One small program, no dependencies, nothing kept on disk.

```sh
slk list                          # the conversations you're in
slk read '#ops' --since 1w        # a channel
slk read '@Dana Scully'           # a direct message
slk read https://acme.slack.com/archives/C012/p1766224800000100   # a thread
slk search 'from:@dana deploy'    # Slack's own search
slk export --since 2d             # what's new or edited everywhere, as JSON lines
slk api conversations.info channel=C012   # any other read-only API method
```

Add `--json` for one JSON object per line, and use `jq` for the rest.

## Set up

Build it with `go build -o ~/.local/bin/slk .`

It needs a Slack **user** token (`xoxp-`) in `SLACK_TOKEN`. In a Slack app, under *OAuth & Permissions*, give the user token only these scopes:

`channels:history` `groups:history` `im:history` `mpim:history` `channels:read` `groups:read` `im:read` `mpim:read` `users:read` `search:read`

Every program you start can read your exported variables. Set the token for the commands that need it, not in your shell profile. On a Mac, this keeps it in the Keychain:

```sh
security add-generic-password -s slk -a "$USER" -w     # asks for the token
SLACK_TOKEN=$(security find-generic-password -s slk -w) slk list
```

## How it behaves

- **It only reads.** It has no command that writes, and `slk api` refuses methods that aren't reads. Leaving write scopes off the token is what guarantees it.
- **It keeps no state.** Ask for a window with `--since`, and ask again for overlap. Whoever stores the output removes the repeats.
- **It says what's missing.** `export` carries on past a conversation it can't read, names it on standard error and exits with a failure.
- **It waits** when Slack asks it to slow down.
- **App messages have their text.** Many apps leave a message's text empty and put it in attachments or blocks. slk includes it.

`export` finds new replies to threads that started in the last two weeks. `--threads 30d` looks back further. It doesn't report deleted messages.

## License

[MIT](LICENSE)
