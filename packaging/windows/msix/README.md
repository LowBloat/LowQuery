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
- **AppData and HKCU writes may be virtualized.** Windows can keep files the package creates under `%LOCALAPPDATA%\Packages\LowBloat.LowQuery_<id>\LocalCache`, and the app, inside the package, sees them in their usual place. In CI, a new file in a folder that already existed still went to the real folder. Files a setup install already left in `%APPDATA%\LowBloat\LowQuery` stay readable, so the Store copy starts with those connections. Passwords are in Windows Credential Manager, which is not virtualized, so both installs share them.
- **AI clients configured under AppData are set up by hand.** "Add to" would write Claude Desktop's and VS Code's files into the package's folder, where they don't look, so the Store copy shows the snippet to paste instead (`ByHand` in `internal/aisetup`). Cursor, Windsurf and Gemini CLI keep their files in the home folder, which is not virtualized, and still get "Add to".
- The package does not ask for `unvirtualizedResources`: Store certification denied it in December 2026.

CI installs the package with a throwaway certificate, checks the alias, that the package reads connections left in the real config folder, and where the activity log goes (`packaging/test/windows-msix.ps1`).

## Submitting a release

1. Open the release workflow run for the tag and download the `microsoft-store-msix` artifact. It is a zip holding the `.msix`.
2. In Partner Center, open LowQuery → **Start your submission** (or update the last one) → **Packages**, and upload the `.msix`.
3. Under **Submission options → Restricted capabilities**, Partner Center asks why the package needs `runFullTrust`. Answer:

   > LowQuery is a desktop SQL client: a Win32 executable written in Go that uses WebView2 for its interface. It runs as a full-trust desktop app to open TCP connections to the user's database servers (PostgreSQL, Oracle, MySQL, SQL Server, Redis, Cassandra, MongoDB, ClickHouse), read and write local SQLite files the user picks, store passwords in Windows Credential Manager, and start its own MCP server process (lowquery mcp) when an AI client the user configured launches it.

4. On the first submission, fill in the Store listing: description, screenshots, category (Developer tools), privacy policy URL `https://lowbloat.app/en/privacy/#lowquery`, and age rating. Leave pricing at Free.
