# modeltap

modeltap is a local HTTP server that puts one API in front of the AI command line tools that you have signed in to:
Claude Code, Codex, Antigravity CLI (`agy`), and OpenCode.

```bash
npm install -g modeltap
modeltap
```

The first `modeltap` finds your tools, asks which ones to use, starts the service, and connects a project. After that,
`modeltap` shows the state.
