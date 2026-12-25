---
name: coding
description: General workflow for making reliable code changes inside the sandbox
tools:
  - list_files
  - read_file
  - search_files
  - edit_file
  - write_file
  - run_tests
  - run_command
  - git
---

Follow a disciplined edit-verify loop:

1. Understand before changing: list the workspace, search for relevant symbols, and read the files you plan to touch.
2. Make the smallest correct change. Prefer `edit_file` with a unique anchor over rewriting an entire file.
3. Verify with `run_tests` (or a targeted `go test ./pkg/...` / build command) after every meaningful change.
4. When a test fails, read the error output carefully and fix the root cause instead of suppressing the failure.
5. Before finishing, summarize:
   - which files you changed and why,
   - what verification you ran,
   - any remaining risks or follow-ups.
