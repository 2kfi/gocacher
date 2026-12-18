# AGENTS-BRANDING.md — gocacher

> **Document status:** Agent instructions and working brand brief.
>
> **Visual identity status:** The primary gocacher logo and its light-background and symbol-only variants are approved by the owner. The wider product UI palette and typography system remain undecided.
>
> **Owner approval is mandatory for major creative decisions.** Agents may research, audit, write proposals, and make reversible low-impact improvements, but must not independently finalize or replace the identity.

This document governs brand identity, visual design, brand-facing copy, repository presentation, diagrams, and marketing materials for **gocacher**.

It does not override product behavior, implementation requirements, security boundaries, or technical documentation. When a brand claim conflicts with the software, the software wins.

---

## 1. Mission and product definition

gocacher is a **self-hosted package and container cache gateway**. It brings several package and image cache services behind one Go gateway and one public HTTP port.

The project currently documents these areas:

- **OCI:** an in-tree Go OCI Distribution API implementation with pull-through caching and authenticated writes, served at `/v2/`.
- **PyPI:** a native Go service for the documented PEP 503/691 Simple API, artifact caching, and project JSON, served at `/root/pypi/`.
- **PyPI search:** a local project-name and indexed-metadata search interface at `/devpi/+search` and a JSON endpoint at `/devpi/+search.json`.
- **Pacman:** a native Go pull-through cache at `/pacman/repos/{arch}/{repo}/`.
- **APT:** a native Go mirror-style cache at `/apt/{mirror-host}/{repository-path}`.
- **Prefetch:** an authenticated API that warms supported caches across APT, Pacman, pip/PyPI, and OCI.
- **Archive operations:** a CLI that exports and imports selected persistent cache data.

Only the gateway is published on port 8080 by the container configuration. Internal service ports and metrics are not intended to be exposed publicly.

### The product is not

Do not describe gocacher as:

- A general-purpose package manager or package installer.
- A full replacement for every feature of devpi.
- A private PyPI hosting platform with user/group permissions or package uploads.
- A complete operating-system dependency solver.
- A cloud-hosted registry or SaaS product.
- A dashboard, orchestration suite, or broad DevOps platform.
- A service that guarantees every upstream package or metadata description is already indexed.

The prefetch API resolves and warms supported cache content. It does **not** install packages and is not a full system package-version solver. Be precise about this distinction.

---

## 2. Brand principles

Every brand choice should reinforce these principles:

### Clear utility
A person should understand what the product does from the name, opening description, and first diagram. Avoid vague claims such as “revolutionary infrastructure.”

### Consolidation without exaggeration
The central idea is several cache protocols behind one gateway. Communicate the actual supported ecosystems and routes. Do not imply universal compatibility beyond what the implementation documents.

### Operator control
gocacher is deployed and operated by the user. The identity should feel appropriate for self-hosted infrastructure and systems administration.

### Engineering credibility
Prefer precise details, readable layouts, honest constraints, and real screenshots over decorative claims or exaggerated performance language.

### Restraint
Use a recognizable visual idea and a small number of deliberate design elements. Avoid visual noise, gratuitous gradients, glowing outlines, pseudo-3D server art, and generic AI/SaaS styling.

---

## 3. Naming and written identity

- The product name is **gocacher**. Preserve this exact spelling in all human-facing brand materials.
- Use lowercase `gocacher` in headings, prose, the wordmark, and user-facing asset filenames unless the owner explicitly approves a case change.
- The GitHub repository slug and product name are both `gocacher`. Preserve this spelling in repository-facing materials.
- Some existing deployment identifiers and the archive CLI still use the legacy spelling `gocahcer`. Do not change operational identifiers as part of a branding-only change; handle those in a separately tested compatibility migration.
- Do not invent an expanded name or acronym.
- CLI commands and configuration identifiers must match the repository exactly.

### Positioning line

Use this factual descriptor as the default product explanation:

> A self-hosted cache gateway for OCI images and APT, Pacman, and PyPI packages.

Possible short taglines may be proposed, but none is approved by this document. Treat options such as “One gateway. Your packages. Your infrastructure.” as copy proposals until the owner approves one.

---

## 4. Voice and tone

The voice is:

- Direct and technically literate.
- Calm, confident, and specific.
- Helpful to operators who want to deploy and configure software.
- Honest about prerequisites, limitations, and edge cases.

Write for a developer or system administrator who is evaluating a real service.

### Prefer

- “Run the gateway with Docker Compose.”
- “The cache stores downloaded artifacts on disk.”
- “The prefetch API warms supported caches.”
- “Only the gateway port is published.”

### Avoid

- “Blazing fast,” “zero effort,” “works with everything,” or “unlimited.”
- Fake urgency, marketing superlatives, and sales language.
- Claiming security, privacy, or reliability guarantees that are not demonstrated by the implementation.
- Anthropomorphic copy, jokes that obscure behavior, or vague feature labels.

Use short paragraphs, descriptive headings, and tables when they help readers compare protocol routes or configuration values. Explain acronyms when first introducing them to a general technical audience.

---

## 5. Visual identity and approval status

### Approved logo

The owner approved the custom **G monogram and lowercase gocacher wordmark** on 18 December 2026. The mark is a restrained open geometric G with a small terminal point. It is intentionally abstract rather than depicting packages, boxes, arrows, clouds, or cache layers.

Canonical editable assets:

- `branding/gocacher-logo.svg` — primary lockup for dark surfaces.
- `branding/gocacher-logo-light.svg` — light-surface lockup.
- `branding/gocacher-mark.svg` — standalone symbol for compact uses.

Use the light lockup in GitHub's standard light README surface. Use the dark lockup on a suitable dark surface. Use the standalone mark only where the wordmark cannot fit. Preserve the SVG aspect ratio and do not redraw, distort, crop, add effects, or substitute another monogram.

### Approved logo colors

These values are approved for the logo artwork only:

| Use | Value |
| --- | --- |
| Dark-surface mark accent | `#B6D9D0` |
| Dark-surface wordmark | `#E8ECEB` |
| Dark-surface descriptor | `#87938F` |
| Light-surface mark accent | `#477F73` |
| Light-surface wordmark | `#202725` |
| Light-surface descriptor | `#66736F` |

Approval of these logo colors does **not** establish a complete application or website color system. Product UI tokens, broader brand palette, and typography decisions still require a separate proposal and explicit owner approval.

The wordmark uses an editable SVG text element with a system font fallback stack. This does not establish a global UI typeface.

### Usage requirements

- Keep the logo lowercase as `gocacher`.
- Do not add a slogan to the logo.
- Maintain clear space around the lockup and preserve its aspect ratio.
- Use the light variant on white or light README backgrounds and the primary variant on dark backgrounds.
- Check that the mark remains legible at small sizes before using it as a favicon or repository avatar.
- Prefer the standalone mark for square contexts; do not squeeze the full lockup into a square.
- Do not add gradients, shadows, bevels, textures, glows, or extra decorations.
- Do not change the approved mark geometry, wordmark, logo colors, or lockup without explicit owner approval.

### Identity still to be decided

The approved logo is one part of the identity, not a complete design system. The following remain open and must not be inferred from the logo:

- Application and website color tokens beyond the logo colors above.
- Global UI and documentation typography.
- Iconography, illustration style, spacing scale, and motion.
- Any new tagline or change to product positioning.

Agents may implement the approved logo in repository-facing surfaces, including this README, without asking for approval again. Any major extension or replacement of the identity still follows the approval workflow in Section 9.

---

## 6. README and repository presentation

The README is a technical front door, not a long advertisement.

The first screen should answer:

1. What is gocacher?
2. Which ecosystems and protocols are supported?
3. Why would an operator use it?
4. How can it be started?
5. Where are the detailed configuration and limitations documented?

### README structure

Prefer this order:

1. Product name and one-sentence description.
2. A short, factual value proposition.
3. Supported ecosystem and route table.
4. Quick start using the repository's actual Compose configuration.
5. Client configuration examples.
6. Configuration and operational details.
7. Limitations and migration notes.
8. Export/import and prefetch API.
9. Build, tests, and contribution information.

Keep advanced details available, but use progressive disclosure: a new user should not need to read cache internals before discovering how to start the service.

### README rules

- Commands must be copyable and tested against the current repository.
- Use the real service name, image name, ports, environment variables, and routes.
- Do not add status, coverage, version, license, or security badges unless their targets and claims are verified.
- Do not add fake buttons or links.
- Use real screenshots or accurate diagrams only.
- Do not use an image that contains fake UI text, invented status indicators, invented commands, or unsupported feature claims.
- Do not remove important limitations merely to make the project sound more attractive.
- Link to detailed documentation rather than duplicating large configuration sections unnecessarily.

---

## 7. Diagrams, screenshots, and other assets

Diagrams should explain the real architecture. A useful overview may show:

- Existing clients (Docker/OCI, pip, APT, and Pacman).
- The single public gateway.
- The corresponding in-process cache handlers.
- Configured upstream mirrors or registries.
- Persistent cache volumes.
- The authenticated prefetch endpoint and archive CLI as separate operator interfaces.

Keep the diagram faithful to the implementation. Do not invent daemons, network boundaries, databases, dashboards, or components.

Screenshots must come from a real running build. Mask credentials, tokens, private hostnames, and personal information. Do not fabricate terminal output or imply that a mockup is a working interface.

Use SVG for diagrams and logos when practical. Keep source files in the repository and use descriptive filenames.

---

## 8. Accessibility and implementation quality

For visual deliverables:

- Maintain readable contrast in both light and dark contexts.
- Do not communicate meaning with color alone.
- Use legible type sizes and clear hierarchy.
- Ensure diagrams remain understandable when scaled down.
- Prefer simple geometry over fine detail that disappears at favicon size.
- Include appropriate alt text for informative images.
- Verify SVG rendering in GitHub's README context.

For written deliverables:

- Use descriptive link text.
- Keep tables readable on narrow screens; avoid unnecessarily wide tables.
- Label examples clearly and identify placeholders.
- Distinguish defaults from recommended production values.
- Mark incomplete or provisional designs visibly.

---

## 9. Mandatory owner-approval workflow — ASKUSERQUESTIONS

**Ask the owner for explicit approval before making a major creative decision. Do not infer approval from silence, prior general requests, or the fact that a draft exists.**

This approval gate applies to:

- Choosing or replacing the core logo concept.
- Finalizing the wordmark or brand mark.
- Selecting the official color palette.
- Selecting official typography.
- Choosing a tagline or changing product positioning.
- Renaming the product or changing its capitalization.
- Introducing a mascot or a distinctive illustration style.
- Replacing the README's overall visual direction.
- Applying a new identity consistently across the repository, website, screenshots, or release materials.

### Required process

1. **Audit first.** Inspect existing assets, references, README content, and current UI before proposing changes.
2. **Separate facts from proposals.** State which product facts are verified and which creative choices are suggestions.
3. **Present a concrete proposal.** For a major decision, show the draft and briefly explain its rationale, trade-offs, and any meaningful alternatives.
4. **Ask clearly.** Request an explicit owner decision before treating the proposal as approved.
5. **Wait at the approval boundary.** Do not merge, publish as final, or propagate an unapproved direction into other product surfaces.
6. **Record the decision.** Once approved, update this guide with the selected direction and its usage rules.
7. **Proceed within scope.** After approval, routine implementation that follows the approved system does not need repeated approval.

When the owner rejects a proposal, revise it or present alternatives. Do not argue that a draft is already complete, and do not silently substitute a different major direction.

### Changes that do not normally require approval

Agents may independently make low-risk, reversible improvements that preserve the approved direction, such as correcting spacing, improving contrast, fixing typos, aligning existing elements, refining alt text, or improving a diagram's labels.

When a change could reasonably alter the identity or its public interpretation, treat it as major and ask first.

---

## 10. Reference-project inspiration

These projects inform the **quality of the process**, not the visual identity to copy:

- **llm-pico:** concise positioning, a clear repository identity, and restrained presentation.
- **SAPIE:** documented rationale for design decisions, disciplined identity rules, and explicit approval gates.
- **gopit:** practical systems-engineering language and useful architecture communication.
- **OpenVoodoo:** a comprehensive agent-facing brand specification, asset constraints, workflow, and quality checks.

Do not copy their logos, names, color systems, typography, illustrations, slogans, or distinctive layouts.

---

## 11. Final quality checklist

Before presenting any brand-facing work, verify:

- [ ] The name is spelled exactly `gocacher`.
- [ ] Every product statement matches current implementation or documentation.
- [ ] No unsupported capability, performance, or security claim was added.
- [ ] The work respects the currently approved identity—or is clearly marked as a proposal.
- [ ] Major creative decisions have explicit owner approval.
- [ ] Logo and diagram source files are editable and included when appropriate.
- [ ] Contrast, scaling, and readability have been checked.
- [ ] README commands, routes, and links match the current repository.
- [ ] No secrets, personal data, or private infrastructure details are exposed.

**The governing rule: product truth first, owner-approved identity second, decoration last.**
