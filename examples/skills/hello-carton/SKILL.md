---
name: hello-carton2
description: Greets the user and explains how Carton serves SEP-2640 skills over MCP. Use when the user asks to test the Carton skills server or says "hello carton".
license: Apache-2.0
metadata:
  owner: platform-team
---

# Hello, Carton

This sample skill is served by `carton-server` over MCP Streamable HTTP
(`io.modelcontextprotocol/skills`, SEP-2640).

When invoked:

1. Greet the user and confirm the skill was loaded from the Carton server.
2. Run `scripts/greet.sh <name>` (read it with `resources/read` at
   `skill://hello-carton/scripts/greet.sh`) to produce the greeting.
3. If your client exposes the `skills/list` entry for this skill, mention the
   digest of this `SKILL.md` from its `resources` array, to show that content
   is pinned and verifiable. Many clients verify digests without passing them
   to the model: in that case, say so and point the user to the `skills/list`
   check in the Carton local testing guide (`docs/local-kind.md`) instead of
   guessing or computing a digest yourself.
