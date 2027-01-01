# SDK compatibility tests

modeltap works with any client that speaks the Anthropic Messages API. You need Go to build it, and none of the
other tools on this page to build or run it.

This folder holds sample clients. Each one uses an official Anthropic SDK to call modeltap and checks that
the SDK can read the replies, streams, and errors. Each SDK runs the same 12 cases on `claude`, `codex`, `agy`, and
`opencode`. The tests use fake CLIs, so they make no model calls.

The images endpoint and Jev are not part of these tests, because the Anthropic SDKs have no call for them.

| Folder | Name in `SDKS` | SDK | Needs |
| --- | --- | --- | --- |
| `python/` | `python` | `anthropic` | `uv` |
| `ts/` | `typescript` | `@anthropic-ai/sdk` | Node and npm |
| `php/` | `php` | `anthropic-ai/sdk` | Docker |
| `go/` | `go` | `github.com/anthropics/anthropic-sdk-go` | Go |
| `java/` | `java` | `com.anthropic:anthropic-java` | Docker |
| `ruby/` | `ruby` | `anthropic` | Docker |
| `csharp/` | `csharp` | `Anthropic` | Docker |

Run these from the root of the repository:

```bash
make -C contract deps   # once: installs the SDKs and gets the Docker images
make test-sdk
```

To use fewer SDKs, install and run only those:

```bash
make -C contract deps-python deps-go
make test-sdk SDKS="python go"
```

The Java, Ruby, and C# images use about 1.2 GB of disk space. After the tests you can remove them. `deps` gets them
again.

```bash
docker image rm maven:3-eclipse-temurin-21-alpine ruby:3.4-alpine mcr.microsoft.com/dotnet/sdk:10.0-alpine
```
