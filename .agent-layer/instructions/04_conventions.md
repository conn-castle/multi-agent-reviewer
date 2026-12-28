## Repository Conventions

- **User-owned file:** Agents must never modify `NORTH_STAR.md`, directly or through another agent, script, generator, or tool. Agents may present proposed changes for the user to review and approve; the user applies edits to this file.
- **Project-specific instructions:** Add or change repository conventions only in `.agent-layer/instructions/04_conventions.md`; regenerate client instruction files with `al sync`.
- **AWS accounts**
  - **Protected permanent MAR installations** require inspection before action. Never delete, reset, truncate, or replace review history, artifacts, configuration, or backups without explicit owner approval naming the exact data to be lost and a verified independent backup first.
  - **Vendor production** hosts the live website and release publisher. Treat changes as production operations.
  - **Disposable development** is for install, upgrade, and uninstall testing. Verify the account is disposable before tearing down or reinstalling.
- **Docker:** Reuse existing builders, caches, and dev images; avoid blanket prunes, volume/orphan removal, or force-removing images. Isolate concurrent tasks with unique image tags, container/Compose names, and output paths. Remove only owned disposable containers/Compose stacks and untag temporary images (`docker image rm --no-prune`) once unused and needed outputs are saved outside Docker. Cap cache on isolated experiment builders, stop them afterward, and restore the prior builder.
- **AWS SSO links:** Give only `<sso_start_url>/#/device?user_code=<CODE>`.
