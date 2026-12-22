# WhatsApp MCP Server

This is a Model Context Protocol (MCP) server for WhatsApp.

With this you can search and read your personal Whatsapp messages (including images, videos, documents, and audio messages), search your contacts and send messages to either individuals or groups. You can also send media files including images, videos, documents, and audio messages.

It connects to your **personal WhatsApp account** directly via the Whatsapp web multidevice API (using the [whatsmeow](https://github.com/tulir/whatsmeow) library). All your messages are stored locally in a SQLite database and only sent to an LLM (such as Claude) when the agent accesses them through tools (which you control).

Here's an example of what you can do when it's connected to Claude.

![WhatsApp MCP](./example-use.png)

> To get updates on this and other projects I work on [enter your email here](https://docs.google.com/forms/d/1rTF9wMBTN0vPfzWuQa2BjfGKdKIpTbyeKxhPMcEzgyI/preview)

> *Caution:* as with many MCP servers, the WhatsApp MCP is subject to [the lethal trifecta](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/). This means that project injection could lead to private data exfiltration.

## Installation

### Prerequisites

- Go
- Python 3.6+
- Anthropic Claude Desktop app (or Cursor)
- UV (Python package manager), install with `curl -LsSf https://astral.sh/uv/install.sh | sh`
- FFmpeg (_optional_) - Only needed for audio messages. If you want to send audio files as playable WhatsApp voice messages, they must be in `.ogg` Opus format. With FFmpeg installed, the MCP server will automatically convert non-Opus audio files. Without FFmpeg, you can still send raw audio files using the `send_file` tool.

### Steps

1. **Clone this repository**

   ```bash
   git clone https://github.com/lharries/whatsapp-mcp.git
   cd whatsapp-mcp
   ```

2. **Run the WhatsApp bridge**

   Navigate to the whatsapp-bridge directory and run the Go application:

   ```bash
   cd whatsapp-bridge
   go run main.go
   ```

   The first time you run it, you will be prompted to scan a QR code. Scan the QR code with your WhatsApp mobile app to authenticate.

   After approximately 20 days, you will might need to re-authenticate.

3. **Connect to the MCP server**

   Copy the below json with the appropriate {{PATH}} values:

   ```json
   {
     "mcpServers": {
       "whatsapp": {
         "command": "{{PATH_TO_UV}}", // Run `which uv` and place the output here
         "args": [
           "--directory",
           "{{PATH_TO_SRC}}/whatsapp-mcp/whatsapp-mcp-server", // cd into the repo, run `pwd` and enter the output here + "/whatsapp-mcp-server"
           "run",
           "main.py"
         ]
       }
     }
   }
   ```

   For **Claude**, save this as `claude_desktop_config.json` in your Claude Desktop configuration directory at:

   ```
   ~/Library/Application Support/Claude/claude_desktop_config.json
   ```

   For **Cursor**, save this as `mcp.json` in your Cursor configuration directory at:

   ```
   ~/.cursor/mcp.json
   ```

4. **Restart Claude Desktop / Cursor**

   Open Claude Desktop and you should now see WhatsApp as an available integration.

   Or restart Cursor.

### Windows Compatibility

If you're running this project on Windows, be aware that `go-sqlite3` requires **CGO to be enabled** in order to compile and work properly. By default, **CGO is disabled on Windows**, so you need to explicitly enable it and have a C compiler installed.

#### Steps to get it working:

1. **Install a C compiler**  
   We recommend using [MSYS2](https://www.msys2.org/) to install a C compiler for Windows. After installing MSYS2, make sure to add the `ucrt64\bin` folder to your `PATH`.  
   → A step-by-step guide is available [here](https://code.visualstudio.com/docs/cpp/config-mingw).

2. **Enable CGO and run the app**

   ```bash
   cd whatsapp-bridge
   go env -w CGO_ENABLED=1
   go run main.go
   ```

Without this setup, you'll likely run into errors like:

> `Binary was compiled with 'CGO_ENABLED=0', go-sqlite3 requires cgo to work.`

## Architecture Overview

This application consists of two main components:

1. **Go WhatsApp Bridge** (`whatsapp-bridge/`): A Go application that connects to WhatsApp's web API, handles authentication via QR code, and stores message history in SQLite. It serves as the bridge between WhatsApp and the MCP server.

2. **Python MCP Server** (`whatsapp-mcp-server/`): A Python server implementing the Model Context Protocol (MCP), which provides standardized tools for Claude to interact with WhatsApp data and send/receive messages.

### Data Storage

- All message history is stored in a SQLite database within the `whatsapp-bridge/store/` directory
- The database maintains tables for chats and messages
- Messages are indexed for efficient searching and retrieval

## Usage

Once connected, you can interact with your WhatsApp contacts through Claude, leveraging Claude's AI capabilities in your WhatsApp conversations.

### MCP Tools

Claude can access the following tools to interact with WhatsApp:

- **search_contacts**: Search for contacts by name or phone number
- **list_messages**: Retrieve messages with optional filters and context
- **list_chats**: List available chats with metadata
- **get_chat**: Get information about a specific chat
- **get_direct_chat_by_contact**: Find a direct chat with a specific contact
- **get_contact_chats**: List all chats involving a specific contact
- **get_last_interaction**: Get the most recent message with a contact
- **get_message_context**: Retrieve context around a specific message
- **send_message**: Send a WhatsApp message to a specified phone number or group JID
- **send_file**: Send a file (image, video, raw audio, document) to a specified recipient
- **send_audio_message**: Send an audio file as a WhatsApp voice message (requires the file to be an .ogg opus file or ffmpeg must be installed)
- **download_media**: Download media from a WhatsApp message and get the local file path

### Media Handling Features

The MCP server supports both sending and receiving various media types:

#### Media Sending

You can send various media types to your WhatsApp contacts:

- **Images, Videos, Documents**: Use the `send_file` tool to share any supported media type.
- **Voice Messages**: Use the `send_audio_message` tool to send audio files as playable WhatsApp voice messages.
  - For optimal compatibility, audio files should be in `.ogg` Opus format.
  - With FFmpeg installed, the system will automatically convert other audio formats (MP3, WAV, etc.) to the required format.
  - Without FFmpeg, you can still send raw audio files using the `send_file` tool, but they won't appear as playable voice messages.

#### Media Downloading

By default, just the metadata of the media is stored in the local database. The message will indicate that media was sent. To access this media you need to use the download_media tool which takes the `message_id` and `chat_jid` (which are shown when printing messages containing the meda), this downloads the media and then returns the file path which can be then opened or passed to another tool.

## Technical Details

1. Claude sends requests to the Python MCP server
2. The MCP server queries the Go bridge for WhatsApp data or directly to the SQLite database
3. The Go accesses the WhatsApp API and keeps the SQLite database up to date
4. Data flows back through the chain to Claude
5. When sending messages, the request flows from Claude through the MCP server to the Go bridge and to WhatsApp

## Troubleshooting

- If you encounter permission issues when running uv, you may need to add it to your PATH or use the full path to the executable.
- Make sure both the Go application and the Python server are running for the integration to work properly.

### Authentication Issues

- **QR Code Not Displaying**: If the QR code doesn't appear, try restarting the authentication script. If issues persist, check if your terminal supports displaying QR codes.
- **WhatsApp Already Logged In**: If your session is already active, the Go bridge will automatically reconnect without showing a QR code.
- **Device Limit Reached**: WhatsApp limits the number of linked devices. If you reach this limit, you'll need to remove an existing device from WhatsApp on your phone (Settings > Linked Devices).
- **No Messages Loading**: After initial authentication, it can take several minutes for your message history to load, especially if you have many chats.
- **WhatsApp Out of Sync**: If your WhatsApp messages get out of sync with the bridge, delete both database files (`whatsapp-bridge/store/messages.db` and `whatsapp-bridge/store/whatsapp.db`) and restart the bridge to re-authenticate.

For additional Claude Desktop integration troubleshooting, see the [MCP documentation](https://modelcontextprotocol.io/quickstart/server#claude-for-desktop-integration-issues). The documentation includes helpful tips for checking logs and resolving common issues.

## Trigger: start Claude when a chat needs it

The bridge can start a headless Claude Code run when a watched chat needs an answer, and send the answer back to that chat. Messages arrive in push, so there is no polling. Without `whatsapp-bridge/store/triggers.json` the trigger does nothing; the file is re-read when it changes.

```json
{
  "role": "primary",
  "owner_name": "Michael",
  "reply_prefix": "🤖 Claude:",
  "claude_path": "C:\\Users\\me\\.local\\bin\\claude.exe",
  "rules": [
    {
      "chat_jid": "123456789@lid",
      "contact_name": "Lisa",
      "keywords": ["Claude", "Claudio"],
      "workdir": "C:\\s\\some-project",
      "prompt_file": "C:\\s\\some-project\\trigger-prompt.md",
      "classifier_prompt_file": "C:\\s\\some-project\\trigger-filter.md",
      "task_prompt_file": "C:\\s\\some-project\\trigger-task.md",
      "task_args": ["-p", "--permission-mode", "dontAsk", "--allowedTools", "Read", "Write", "Edit"]
    }
  ]
}
```

- **Replies to the trigger answer at once too.** A message that answers one of the trigger's own messages with WhatsApp's Reply counts as naming a keyword.
- **Keywords answer at once.** A message naming a keyword (whole word, any case) starts a run straight away. Keywords count only in the message's own text: a quoted message never reaches the trigger. Keywords arriving while a run is going wait for their own turn.
- **Other messages go through a filter.** With `classifier_prompt_file`, any other message from the contact opens a batch. Every message in the chat, from either side, pushes it back until the chat has been silent for `debounce_seconds` (10), at most `max_debounce_seconds` (60) after the first. Then a small model (`claude -p --model haiku`, no tools: `classifier_args` overrides it) reads the recent conversation with the prompt file and ends with `VERDICT: YES` or `VERDICT: NO`. Only a YES starts the full run, which can still decide not to answer. Without `classifier_prompt_file` only keywords start a run.
- Messages starting with `reply_prefix` (the trigger's own replies) and messages older than `max_age_seconds` (120; the backlog delivered after a reconnect) never start anything. The owner's own messages never open a batch.
- Claude runs in `workdir` with the prompt file, the last `context_messages` (30) messages and the marker of the new ones on stdin. By default it gets only `Read`, `Grep`, `Glob` and `WebSearch` and no MCP server (`claude_args` overrides this). It prints the reply, or `NO_REPLY` when the message was not meant for it. Only the bridge sends, and only to the chat that triggered the run; it also stores the reply it sent, since WhatsApp does not echo a message back to the device that sent it.
- **More than one PC on the same number:** every linked device receives every message. Run one bridge as `"role": "primary"`, the others as `"fallback"`: a fallback waits `fallback_delay_seconds` (420) and answers only if no message starting with `reply_prefix` reached the chat since the trigger. `"off"` disables the trigger.
- **Files and tasks.** The run may end its answer with directive lines. `ATTACH: <path>` sends a file of the rule's `workdir` (never outside it, never `.git` or `.claude`, at most `max_attachment_mb`, 50) to the same chat. `TASK: <what to do>` starts a second run with the rule's `task_prompt_file` and `task_args`, which say what it may do (for example writing files, a few allowed commands, a Drive server, `--chrome`); give it `--permission-mode dontAsk` so anything not on its allow list is denied. Its answer and `ATTACH:` lines go to the same chat; it cannot start another task. It times out after `task_timeout_seconds` (900); on failure the chat gets `task_failed_text`, if set.
- **Photos, documents and voice notes.** When a run starts, the photos and documents in its conversation are downloaded and shown as `[image <path>]` or `[document <path>]`; the chat's media folder is passed with `--add-dir`, so the run can open them with `Read`. With `transcribe_url` set, a voice note is downloaded and sent to that OpenAI-compatible `/v1/audio/transcriptions` endpoint (`transcribe_model`, `transcribe_language`, `transcribe_timeout_seconds` 300); the transcript is stored as the message's text and goes through keywords and the classifier like any other message. For example, faster-whisper on CPU in Docker:

  ```
  docker run -d --name whisper --restart unless-stopped -p 127.0.0.1:8765:8000 -v whisper-hf-cache:/home/ubuntu/.cache/huggingface/hub ghcr.io/speaches-ai/speaches:latest-cpu
  curl -X POST http://127.0.0.1:8765/v1/models/deepdml/faster-whisper-large-v3-turbo-ct2
  ```

  with `"transcribe_url": "http://127.0.0.1:8765/v1/audio/transcriptions"`, `"transcribe_model": "deepdml/faster-whisper-large-v3-turbo-ct2"`, `"transcribe_language": "it"`.
- **Follow-ups.** For `followup_seconds` (600) after one of our replies, the contact's messages skip the classifier and go straight to the run: a "yes" to a question it asked carries no keyword. Follow-ups work without `classifier_prompt_file` too: then only keywords, Replies and follow-ups start a run.
- **Called by name or not.** The prompt tells the run how it started: `CALLED BY NAME` when a keyword is in the new messages, `NOT CALLED BY NAME` when the filter or a follow-up started it. The rule's instructions can give the two a different scope (for example: anything when called by name, only work topics otherwise).
- **One turn at a time per chat, in order.** Each message that calls Claude gets a turn of its own: its run and, if any, its task. While a turn is going the next ones wait and show `waiting_reaction` (⏳) at once; only the message being handled shows 👀 and then ✅. The prompt marks the turn's messages with `>>` and the ones that wait with `++`, so a run leaves them alone. A message without a keyword that follows a queued one from the same person, with no reply of ours in between, is a piece of the same request and joins its turn (no reaction of its own). A run whose waiting message was already dealt with prints `ALREADY_DONE`: ✅ and no text. A fallback never shows ⏳. The queue is in memory: a restart loses it and leaves the ⏳ there.
- **Feedback in the chat.** When a run takes a message on, the bridge reacts to it with `ack_reaction` (👀); at the end the reaction becomes `done_reaction` (✅), or `failed_reaction` (❌) when the run or the task fails, and it is taken back when the run decides the message is not for it. A task keeps 👀 until it is done. With `working_text`, a run still going after `working_after_seconds` (30) sends that text, and so does a task whose run gave no text of its own.
- Try a rule without sending anything: `whatsapp-bridge.exe --trigger-dry-run "<message>" [chat JID]` runs the filter (for a message without keywords) and Claude on the stored conversation plus that message, and prints the verdict, the reply, the files it would attach and the task it would start (a dry run never runs a task).
- Do a task by hand, as a `TASK:` line would: `whatsapp-bridge.exe --trigger-task "<task>" [chat JID]`. Unlike the dry run it does the task (files, commits, email drafts), but it prints the message and files instead of sending them.
