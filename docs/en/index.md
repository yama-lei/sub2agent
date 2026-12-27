---
layout: home
hero:
  name: sub2agent
  text: Agents in the cloud, projects on your machine
  tagline: sub2agent is an ACP client for local and cloud agents. sub2agentd is a self-hosted agent proxy that lets a team share a pool of accounts. Use either one alone, or both together.
  image:
    src: /shades.svg
    alt: Shades, the sub2agent pixel rabbit mascot
  actions:
    - theme: brand
      text: Quick start
      link: /en/guide/quickstart
    - theme: alt
      text: Self-host
      link: /en/guide/self-host
features:
  - title: ACP client
    details: Use Claude Code, Codex or any ACP program on your machine in one full-screen interface. You can also open a cloud CLI in its own terminal UI.
    link: /en/reference/cli
    linkText: See the commands
  - title: Agent proxy server
    details: It shares the whole agent, not just a model API. Vendor CLIs run in a server sandbox with pooled accounts, and admins manage accounts, users, API keys and usage in one place.
    link: /en/guide/self-host
    linkText: Deploy the server
  - title: Tools run locally
    details: A cloud agent asks to read and write project files or run commands. The client checks your local settings and limits write paths and shell calls.
    link: /en/guide/architecture
    linkText: Learn about permissions
  - title: Return to background work
    details: Let the current turn continue when you close the interface. Come back to the same folder to check progress, answer approvals or pick another session.
    link: /en/guide/quickstart#background
    linkText: Try switching sessions
---
