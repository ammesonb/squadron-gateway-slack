# Technical reference

## `builtins.gateway.post` payload

| Field     | Type    | Meaning |
| --------- | ------- | ------- |
| `text`    | string  | Required for a message. The message, in Slack mrkdwn. |
| `root_message_id` | string | Optional saved root ID. Associate the current Squadron thread with that conversation before posting; see below. |
| `blocks`  | array   | Optional Block Kit blocks. `text` is still sent with them. |
| `root`    | boolean | Replace the request's top-level message with this post instead of replying. Posts it if the request has none yet. |
| `channel` | string  | Optional channel name or ID to open the request's thread in. Used only when the mission thread has no Slack conversation yet; otherwise the existing thread's channel wins. A name needs `channels:read`/`groups:read`, and one that can't be found falls back to the default channel. |

Files a mission attaches to the post are uploaded into the same thread.

The gateway appends its observed run list after the root's `text`, plus
`Requester: <@user>` for starts from `/squadron`. With `blocks`, these appear
in a final `context` block. Each mission ID is listed once, in first-seen order.
A new run's post, edit, question or notification refreshes the list while
preserving the current root body. Run links use the supplied URL; labels use
the mission name when supplied, otherwise the run ID. Runs without a supplied URL appear as
plain text. Later events can supply a missing name or link.

Every post returns the ID of the message it created or replaced, as
`<channel>/<ts>`: the new top-level message, the reply, or the rewritten
top-level message. Slack only guarantees a `ts` is unique within one
conversation, so the ID carries the channel too.

## Post into a saved case conversation

When resuming a case in a new Squadron mission thread, include the saved root message
ID in its first post:

```json
{"root_message_id": "C012345/1793100000.000001", "text": "Ready for review."}
```

The gateway associates the current Squadron thread with the saved conversation, then
posts the reply and returns its message ID. Subsequent posts, human asks, notifications,
and forwarded missions reuse the saved association, including after a gateway restart.
Forwarded missions already carry that same Squadron thread ID and need no new association.
`root_message_id` is optional because only `text` is listed in the schema's `required` array.
When supplied, its pattern checks the channel/timestamp shape rather than a fixed ID length.
Each call still posts a message; repeating the ID preserves the association but does not
deduplicate replies. Omit the field to retain the existing routing behavior.

The ID must be a root recorded in this gateway's checkpoint. Unknown roots and reply IDs
are rejected without posting. Restore the gateway checkpoint if it was lost. Validation
uses saved records, not a Slack history lookup; a deleted or inaccessible root fails when
Slack receives the message. A checkpoint-write failure prevents posting and leaves the
previous association intact. If Slack delivery fails after association, the association
remains saved for subsequent calls.

Only the current Squadron thread gains an association. Other thread associations,
existing starter messages, and already-posted questions stay where they are. An already
associated thread can repeat the same ID, but a different ID is rejected. The existing
posting path adds the current run to the destination's footer; prior missions are not moved.

`text`, `blocks`, and files work as usual. `root: true` updates the selected root instead
of replying, and the existing conversation's channel takes precedence over `channel`.
`root_message_id` applies to `gateway.post` only; editing a saved message does not establish
an association. No Squadron or SDK change is required.

## `builtins.gateway.edit` payload

`id` is an ID a post returned. `text` and `blocks` are as for a post and
replace the whole message, through `chat.update` on that channel and `ts`.
`attachments` are as for a post: the files are uploaded into the mission thread's
Slack conversation, or under the edited message if there is none. They're added; files
posted earlier stay.

- **The request's top-level message:** the run list and requester are added
  back, as on a `root` post.
- **Refused:** a question's message, because the gateway rewrites it itself
  when it's answered; a payload with `channel` or `root`, because an
  edit can't move a message; and an ID that isn't `<channel>/<ts>`.
- **Message IDs:** retain the ID returned by a post to edit it later. The gateway
  stores conversation roots and question IDs; other post IDs are returned only.

## How related missions share a conversation

The gateway uses `ThreadID`, which identifies a mission thread (a chain of
related Squadron runs), to group posts, questions and notifications in one Slack
conversation. Edits use the message ID to select a message and `ThreadID` to
locate the shared conversation for attachments and root attribution.

1. A `/squadron` start reserves a mission thread ID and supplies it to
   `run_mission`. Events for that thread wait until the gateway posts and records
   the starter message in the selected channel or DM.
2. An existing conversation receives replies, even if a later mission supplies
   a different channel override.
3. For other starts, the first post or notification becomes the root, in its
   channel override or the configured default channel. A first question creates
   a summary root in the default channel and posts the question beneath it.
4. `root: true` replaces the complete root content with the supplied content,
   preserving the run list and requester.

Root lookup, creation and recording are serialized per mission thread, so
concurrent first messages share a root while unrelated threads proceed
independently. A failed Slack request returns an error. If Slack accepts a root
but its response is lost, the gateway cannot record its ID; a later attempt may
create another root. The lock does not provide exactly-once delivery across
network failures.

## State

The checkpoint saves `latest` and `conversations` when they change. A missing or
unreadable file starts them empty. Entries are retained until the checkpoint is
removed.

| State | Purpose |
| ----- | ------- |
| `latest` | Newest processed question event time, used for catch-up. Only moves forward. |
| `conversations` | Mission thread ID → Slack root reference, body text/blocks, observed run IDs, names and URLs, optional requester, and pending footer update. Restores the conversation and run list on startup when the checkpoint file is available. |
| `conversation_aliases` | Associated mission thread ID → saved conversation key. Restored with the conversations so resumed messages keep their destination. |
| `messages` | Tool call ID → posted question's channel and timestamp. Prevents duplicate questions within the process and locates them for answer edits. In memory only; questions posted before restart cannot be edited from this map. |

Only conversations started through `/squadron` have a requester line. Each run
link identifies that individual run. If a footer update fails, the gateway
retains it as pending and retries on the next message for that mission thread.

## Slack IDs

- Question buttons and selects use `sq::<tool_call_id>::<choice>`, with
  `__select__` for a multi-select and `__answer__` for the Answer button.
  IDs are cut to 255 bytes.
- The start form's callback ID is `sq-start`. Each input's block ID is
  `sq-in::<type>::<name>`, and its private metadata holds the picked mission
  and the channel `/squadron` was run in.
- The Answer modal's callback ID is `sq-answer`. A choice question's Other
  button opens it with the same `__answer__` action ID. On a multi-select
  question the button's value is `multi`, and the typed answer is sent as a
  one-item JSON array.

## Local development

Point your config at a locally built binary:

```hcl
gateway "slack" {
  version  = "local"   # skips the GitHub download; omit source
  settings = { ... }
}
```

```bash
go build -o gateway .
mkdir -p ~/.squadron/gateways/darwin-arm64/slack/local
mv gateway ~/.squadron/gateways/darwin-arm64/slack/local/gateway
```

Use your platform's `GOOS-GOARCH` in the path.

## Preview messages without Slack credentials

Run the real message handlers against local fake Slack and MCP servers:

```bash
SQUADRON_SLACK_PREVIEW="$PWD/slack-calls.json" \
  go test -run '^TestMockSlackPreview$' -count=1 -v
```

The output records outgoing API payloads for externally started and slash-command
started cases, including root edits, threaded replies, edits by ID (and a
refused edit of a question), questions, failures, and
checkpoint reload. No Slack app or model is contacted. The JSON `checks` report
whether the cases kept one thread. A passing walkthrough means the capture
completed; false checks remain visible as behavior to investigate. The recorder
supplies mission events and answers directly to the gateway. Use a running
Squadron instance and a Slack test app to exercise mission execution and Socket
Mode delivery. Keep the generated JSON outside version control.
