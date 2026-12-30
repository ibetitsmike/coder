# Secret warnings in the chat composer

This page documents the secret warnings of this fork's `main`.
It is for a user who pastes logs, config files or commands into a Coder Agents chat and wants a warning before a credential in that text is saved, sent or uploaded.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Secret warnings exist only with the `fork-secret-warnings` experiment.
Start the server with `--experiments=fork-secret-warnings` or set `CODER_EXPERIMENTS` to include `fork-secret-warnings`.
A fork experiment is not safe for production use and can change or be removed at any time.

## What the composer checks

The browser checks the text of the chat composer after every change, on the **Agents** page and in an open chat.
The check runs only in the browser.
It sends nothing to the server or to a scanner, and it writes no matched value to a log, to telemetry or to the warning text.

These kinds of values count as credentials:

- AWS access key IDs, such as values that start with `AKIA` or `ASIA`.
- Google API keys, which start with `AIza`.
- Azure storage account keys in an `AccountKey=` connection string.
- GitHub tokens, such as `ghp_`, `gho_`, `ghs_` and `github_pat_` tokens.
- Private key blocks, from `-----BEGIN ... PRIVATE KEY-----` to the end of the block.
- JSON Web Tokens.
  A token right after a letter, digit, `_` or `-` doesn't count, which keeps the check fast on long base64 text.
- Slack tokens, which start with `xox`.
- Stripe live secret and restricted keys.
- API tokens with a known prefix, such as `sk-`, `glpat-`, `npm_`, `pypi-` and `hf_`.
- DigitalOcean tokens, such as `dop_v1_` followed by 64 hex digits, and Shopify tokens, such as `shpat_` followed by 32 hex digits.
- Bearer tokens after the word `Bearer`.
- Values assigned to a name such as `password`, `secret`, `api_key` or `token`.

The last three kinds count only when the value looks random: it must have enough entropy and mix at least three of lower case letters, upper case letters, digits and other characters.
An assigned value doesn't count when it names a variable or a setting, such as `process.env.API_KEY`, `$TOKEN` or `config.db.password`, or when it is a placeholder, such as `changeme` or `example`.
UUIDs, commit hashes, checksums, chat IDs and other identifiers don't count.

The check reads the text you type or paste into the editor.
It also reads the quote and the note of each inline comment chip that the `fork-versioned-parts` experiment adds, since both are sent with the message.
It doesn't read the content of a file reference chip or the answer to an agent's question.

## What happens

When the text looks like it holds a credential:

- The composer highlights each value in place and names the kinds it found above the editor.
  A value in an inline comment can't be highlighted in the chip, so the warning says it is in an inline comment.
  The warning never repeats a value.
- The draft isn't saved to the browser's local storage.
  The composer keeps the last draft it saved before the credential appeared, and saves again once the text no longer holds one.
  This covers the draft of a new chat, the draft of an open chat, the draft of an earlier message you edit and a queued message you edit, including the inline comments in each.
- A large paste that holds a credential stays in the editor as text instead of becoming a file attachment, so nothing is uploaded before you review it.
- Sending holds the message and offers **Edit** and **Send anyway**.

**Edit** puts the cursor back in the editor and sends nothing.
The text stays in the editor, so you can remove the value and send again.

**Send anyway** sends the text you reviewed one time.
It applies only to that text and its inline comments.
Any change to the text or to an inline comment, including adding or removing one, drops the held message, and the next send asks again.
A later message that holds a credential also asks again.

With the experiment off, the composer behaves like upstream Coder.

## The ruleset

The rules live in `site/src/pages/AgentsPage/utils/forkSecretRules.json`.
Each rule has an ID, a label, a pattern and optional limits for entropy and character classes.
The patterns use only syntax that JavaScript and the Go RE2 engine read the same way, so the server uses the same rules.
The server has its own scanner in `coderd/x/forksecrets`, with a copy of the ruleset.
Its test checks that the copy is current and that Go finds the same values as the browser in the fixtures.

The fixtures in `site/src/pages/AgentsPage/utils/forkSecretFixtures.json` are synthetic.
Their secret values are split into parts that the tests join, so no complete credential-shaped value is in the repository.

## False positives

The tests measure false positives on non-sensitive text:

| Sample                                                                                                                                                   | Messages | Flagged |
|----------------------------------------------------------------------------------------------------------------------------------------------------------|---------:|--------:|
| Generated messages with UUIDs, ULIDs, commit hashes, SHA digests, package integrity hashes, base64 data, pod names, variable references and placeholders |   10,000 |       0 |
| Hand-written chat messages about builds, logs, commands, config and reviews                                                                              |       21 |       0 |
| Benign fixtures that sit close to a rule, such as public keys, certificates, placeholders, variable references and bare prefixes                         |       27 |       0 |

The rules can still miss a credential that has no known shape, and can flag random text after a word such as `token:`.
The warning is a guard against accidents, not a data loss prevention system.
