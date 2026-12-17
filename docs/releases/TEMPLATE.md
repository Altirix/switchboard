<!--
Release notes template. Copy this file to docs/releases/<version>.md, for example 0.3.0.md for the tag v0.3.0.
Fill it in. Then delete every comment, and each section with nothing to say.

How to write them:
- Describe only what this release adds or changes since the last one.
- Read the pull requests merged since the previous tag to find them.
- Write for the owner who runs agents through Switchboard, and for the person who runs the host.
- Say what they can now do, not how the code does it.
- Short plain sentences, one change per bullet. Follow the writing rules of docs/developer-guide.md, section 7.
- No pull request numbers here. The Release workflow adds GitHub's list of merged pull requests after these notes.
- The Release workflow stops at its first job when this file is missing.
- For a release published by hand, add that list yourself. Section 9 of the developer guide gives the commands.
- Keep the section order below, so that every release reads the same way.
-->

# Switchboard <version>

<!--
Two or three sentences: what this release is about. For the first release, say what Switchboard is.
For later releases, also say whether the config of the last release keeps working.
Say whether an update needs more than a NixOS switch.
-->

## <Area>

<!--
One section for each area that changed, most visible first. Reuse a name when it fits.
Areas used so far: Sessions, Projects and kinds, Git, Units and claims, Records, Samples, Portal, Operations.
-->

- <What a person can now do.>

## Running a server

<!-- What changes for the person who runs the host: NixOS options, config keys, secrets, upgrade steps. Point to docs/nixos.md for the details. -->

- <Change, with the option or file it touches.>

## Under the hood

<!-- Speed, size, code and check changes that a person notices, or that build trust. Skip internal detail. -->

- <Change.>

## Fixed

<!-- Bugs fixed since the last release, as the person saw them. -->

- <What was wrong, and that it now works.>

## Known gaps

<!-- Anything not yet tried, not yet working, or limited, said plainly. -->

- <Gap.>

## Licence

Switchboard uses the [PolyForm Noncommercial License 1.0.0](https://polyformproject.org/licenses/noncommercial/1.0.0/). You can use, change and share it for any noncommercial purpose.
