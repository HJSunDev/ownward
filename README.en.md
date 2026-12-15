<img src="assets/brand/readme-hero.en.webp" width="100%" alt="Ownward · Your memory. Your choice of agent. Two agents share a file of notes linking a date, a place and a lesson.">

[Get started](#use) · [User guide](docs/delivery/package-guide.md#en) · [Privacy](#privacy) · [简体中文](README.md)

**Ownward** is an open-source personal memory system you control. Different AI agents can share a library of knowledge, decisions and lessons on your computer. When another agent takes over, it can check the original notes and see what changed.

Suppose you ask an agent to save the plan for an exhibit handover and what went wrong last time. You update the schedule later. A few weeks pass and you switch agents.

> **You**　Is the Birch exhibit handover still on Friday? What should I bring?
>
> **Agent**　It moved to **Saturday afternoon**, still at the **north gate**. Bring **two printed checklists** so each side can keep a signed copy. Last time the network went down and nobody could sign the digital one.

The time changed. The lesson still applies. The new agent found both in your notes without you having to mention the outage or dig through old chats.

## What you can do

- **Find the same note from different angles.** A travel note can relate to a city, the people you traveled with and how you got there. Look it up by destination or trace “allow an extra half hour for train transfers with my parents” back to the trip that prompted it.
- **Check whether old advice still applies.** An announcement can remain unchanged even as a later amendment limits who it covers. An agent can check the original for changes and follow links to corrections before relying on an earlier answer.
- **Find evidence in a long document.** Does the emergency generator power the display case dehumidifiers? In a cross-session test with a synthetic log of about 73,000 Chinese characters, an agent traced the corridor lights to a generator and the dehumidifiers to batteries. A linked correction showed that emergency power now covered the east wing as well as the west.
- **Reuse a fix in another project.** After a build fails, save the cause, the affected versions and the steps that worked. The next time the symptoms appear, an agent can check whether the same fix applies.

<a id="use"></a>
## Get started

<a id="build"></a>
### Get the program

You'll need an agent app that supports **MCP over stdio** and a complete Ownward package for your platform.

Ownward is in pre-release. There are no prebuilt packages on [GitHub Releases](https://github.com/HJSunDev/ownward/releases) yet. To [build from source](docs/engineering/build-and-verify.md) on Windows x64, you'll also need a matching vector bundle or the exact Ownward runtime ZIP.

### Connect an agent

Add a local MCP server named `ownward` to your app. This Windows example works with apps that use `mcpServers`. Replace both paths with absolute paths on your machine. Use a separate, empty library for your first try.

```json
{
  "mcpServers": {
    "ownward": {
      "command":
        "D:/Ow/bin/ownward.exe",
      "args": [
        "mcp",
        "--data-dir",
        "D:/OwnwardDemo"
      ]
    }
  }
}
```

On macOS and Linux, point the app at `bin/ownward`. Keep the `embedding/` directory beside the executable. Your app starts the service. Ask the agent to call `ownward_rules` to check the connection.

### Try it in two chats

**Save two notes in the first chat.**

> Use Ownward to save these two notes separately.
>
> 1. The Birch exhibit handover is every Friday morning at the north gate.
> 2. At the last Birch handover, the network went down and we couldn't sign the digital checklist. Bring two printed copies next time so each side can keep a signed copy.

**Update the time in the same chat.**

> Move the Birch exhibit handover from Friday morning to Saturday afternoon. Change only the time and keep the original note.

**Open a fresh chat and send just this question.** You can also switch to a different agent connected to the same library.

> Check Ownward for the Birch exhibit handover. When and where is it now? What should I bring? Quote the current arrangement, the original wording and the note behind your recommendation.

Look for **Friday morning in the original**, **Saturday afternoon at the north gate in the current note**, and **the reason for two printed copies**.

<a id="architecture"></a>
## How it works

Connecting an agent does not import past chats. As soon as an agent saves a note, you can search by keyword and follow explicit links. A bundled model runs locally to index short notes and passages from longer documents, helping agents find relevant material even when the wording changes.

Your agent interprets the evidence and acts on it. For automatic links across documents, you can connect a separate [semantic worker](docs/delivery/package-guide.md#worker-en). The walkthrough above needs no additional model service for Ownward.

<a id="privacy"></a>
## Data and permissions

- **You hold the library.** On the same computer and OS account, point agents at the same directory to share memory. You can move to another computer with backup and restore, and rebuild the search index from your library.
- **Check where content goes.** An agent using a cloud model may include retrieved material in its requests. An optional external organizer receives the material it processes and related context. Providers may charge for these requests.
- **You choose what to keep.** Lower a note's priority in broad searches, archive it for later, or erase a sensitive passage while keeping the rest. Ordinary connections can edit and permanently erase information. Only connect apps you trust. Manage exported backups separately.

See the [user guide](docs/delivery/package-guide.md#en) for step-by-step instructions.

<a id="verify"></a>
## Learn more

- [Docs](docs/README.md), [product requirements](docs/product/requirements.md) and [architecture](docs/architecture/overview.md) (Chinese) · [Build and verify](docs/engineering/build-and-verify.md)
- [Open an issue](https://github.com/HJSunDev/ownward/issues) · [Contributing](CONTRIBUTING.md) · [Report a security issue privately](SECURITY.md)

Ownward's code is licensed under [Apache 2.0](LICENSE). The bundled model and runtime have their own [Gemma terms](third_party/embeddinggemma/GEMMA_TERMS_OF_USE.md) and [llama.cpp license](third_party/llama.cpp/LICENSE).
