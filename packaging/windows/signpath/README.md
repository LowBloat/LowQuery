# Signing the Windows release with SignPath

The release workflow signs `lowquery.exe` and the setup with Authenticode through [SignPath Foundation](https://signpath.org), which signs open-source projects for free. Until the repository has the settings below, releases build unsigned as before.

SignPath Foundation turned down LowQuery's first application in December 2026, so signing is off and the README has no code signing policy. If it is accepted later, add back to the README a "Code signing policy" section (heading id `code-signing-policy`, which the release notes link to) naming SignPath.io and SignPath Foundation, the committers, reviewers and approvers, and how outside changes are reviewed.

## In SignPath

1. Add the predefined trusted build system **GitHub.com** to the organization and link it to the project.
2. Create the project with the slug `LowQuery` and the repository URL `https://github.com/LowBloat/LowQuery`.
3. Add two artifact configurations with these slugs and the XML of the files here:
   - `lowquery-exe`: [lowquery-exe.xml](lowquery-exe.xml), the app executable.
   - `setup-exe`: [setup-exe.xml](setup-exe.xml), the NSIS setup.
4. Use the signing policy `release-signing`, with manual approval. Give the CI user the submitter role and the maintainer the approver role.
5. Create an API token for the CI user.

## In GitHub (Settings → Secrets and variables → Actions)

- Variable `SIGNPATH_ORGANIZATION_ID`: the organization ID from SignPath. Signing is on once it is set.
- Secret `SIGNPATH_API_TOKEN`: the CI user's API token.
- Optional variables `SIGNPATH_PROJECT_SLUG` and `SIGNPATH_SIGNING_POLICY_SLUG` if the slugs differ from `LowQuery` and `release-signing`.

## During a release

The Windows job sends two signing requests and waits up to 3 hours for each:

1. `lowquery.exe`. The setup and the portable zip are then built from the signed file.
2. The setup.

Approve both in SignPath. The workflow then checks both signatures (the setup's and the one inside the zip) and signs the setup for the updater with the minisign key. It also adds the link to the code signing policy to the release notes.
