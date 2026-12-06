# Microsoft Store package

`packaging/windows/build-msix.sh` builds `build/store/LowQuery-<version>-windows-x64.msix` from the same `lowquery.exe` as the setup. The Store signs the package, which is how Windows users get a signed LowQuery without a code signing certificate.

**Identity.** The manifest uses the identity Partner Center reserved under Product management → Product identity:

| Field | Value |
| --- | --- |
| Package/Identity/Name | `LowBloat.LowQuery` |
| Package/Identity/Publisher | `CN=410B2CD6-64E3-4957-B02E-7559FA08B767` |
| Package/Properties/PublisherDisplayName | `LowBloat` |

**What changes for the Store copy.**
- **Updates come from the Store.** The app detects its package and does not download releases from GitHub (update channel `store`).
- **AI clients** start `lowquery mcp` through the execution alias `%LOCALAPPDATA%\Microsoft\WindowsApps\lowquery.exe`, which does not change between versions.
- **Files and registry are not virtualized** (`unvirtualizedResources`). Connections, passwords, drafts and the WebView2 profile are in the same places as with the setup, and "Connect" in AI setup edits the AI clients' real configuration files.

CI installs the package with a throwaway certificate and checks the alias and the config folder (`packaging/test/windows-msix.ps1`).

## Submitting a release

1. Open the release workflow run for the tag and download the `microsoft-store-msix` artifact. It is a zip holding the `.msix`.
2. In Partner Center, open LowQuery → **Start your submission** (or update the last one) → **Packages**, and upload the `.msix`.
3. Under **Submission options → Restricted capabilities**, Partner Center asks why the package needs `runFullTrust` and `unvirtualizedResources`. Answer:

   > LowQuery is a desktop SQL client (Win32, Go + WebView2), so it needs runFullTrust. It needs unvirtualizedResources because it shares its configuration with the non-Store install: saved connections in %APPDATA%\LowBloat\LowQuery, drafts in its WebView2 profile, and passwords in Windows Credential Manager. Its "Connect" button also adds an MCP server entry to the user's AI clients' configuration files (Claude Desktop, Cursor, VS Code, Windsurf, Gemini CLI). That only happens when the user asks for it, and the file has to be the real one for those clients to see the entry.

4. On the first submission, fill in the Store listing: description, screenshots, category (Developer tools), privacy policy URL `https://github.com/LowBloat/LowQuery#code-signing-policy`, and age rating. Leave pricing at Free.
