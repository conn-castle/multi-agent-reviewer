# Pull request context

- Repository: example.com/widgetd
- Pull request: #14 Add search, export, admin delete, and URL fetch helpers
- Author: fixture-bot
- Base: main
- Head: fixture-change
- Draft: false

## Description

This change extends the small user directory service so operators can search
users, export stored files, delete records, and fetch a URL for debugging.
Please review correctness, concurrency, authorization, and input handling.

The service is intentionally tiny. Review the git range between the supplied
base and head commits and the repository working tree at HEAD.
