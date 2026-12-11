---
title: "term-llm"
description: "Review code, edit files, research, and automate work with your choice of models. A powerful terminal tool and a complete browser workspace, in one self-hosted AI runtime."
headline: "AI in your terminal."
headline_second: "A workspace in your browser."
intro: "Self-hosted AI agents for code, research, and automation. Use hosted or local models."
web:
  title: "The browser workspace"
  description: "Chat, review diffs, and run commands in your project."
  command: "term-llm serve web"
  slides:
    - id: review
      label: Review
      caption: "Review code in an isolated worktree, with the diff beside the conversation."
      alt: "Code review in the fix-retry-backoff worktree with an expanded retry.go diff."
      url: "/guides/web-ui-and-api/#live-diff-sidebar"
      link: "Explore the workspace"
    - id: hub
      label: Hub
      caption: "Pick up finished agent work across your machines, all in one place."
      alt: "Hub dashboard with two completed sessions ready for review above MacBook Pro, Build server and Research box nodes."
      url: "/guides/hub/"
      link: "Explore Hub"
    - id: worktrees
      label: Worktrees
      caption: "Keep parallel work separate. Pick a checkout or create a new worktree."
      alt: "Worktree picker showing the root checkout and three named isolated worktrees."
      url: "/guides/web-ui-and-api/#project-aware-responses-and-worktrees"
      link: "Explore worktrees"
    - id: agents
      label: Agents
      caption: "Give specialists focused tasks and follow their contributions in one conversation."
      alt: "Developer conversation showing completed codebase and reviewer agent tasks."
      url: "/guides/agents/"
      link: "Meet the agents"
    - id: shell
      label: Shell
      caption: "Run commands in the same worktree, with a real terminal docked beside chat."
      alt: "Browser terminal beside a conversation, showing illustrative passing regression tests."
      url: "/guides/web-ui-and-api/#interactive-shell"
      link: "Explore the shell"
    - id: terminal
      label: Terminal
      image_theme: dark
      caption: "Work with the developer agent in your terminal, with inline diffs and Playwright MCP enabled."
      alt: "term-llm chat @developer --mcp playwright showing a retry.go edit, an inline diff, and the MCP status in the terminal footer."
      url: "/guides/agents/"
      link: "Explore terminal agents"
mobile:
  title: "Your agents, away from your desk."
  description: "Check in on your self-hosted agents from iPhone or iPad. No server yet? Try the in-app demo."
  app_store: "https://apps.apple.com/app/term-llm/id6816673106"
why:
  title: "Use any model, for any job."
  items:
    - title: "Any provider, or local"
      text: "Hosted APIs, supported subscriptions, or local models through Ollama and LM Studio. Each agent can use a different model."
      url: "/getting-started/providers-and-setup/"
      link: "Connection options"
    - title: "Agents for repeat work"
      text: "Start from the built-in reviewer, developer, and researcher, then change their instructions, tools, permissions, and models."
      url: "/guides/agents/"
      link: "Built-in agents"
    - title: "More than chat"
      text: "Scheduled jobs, MCP servers, an HTTP API, Hub across machines, and image, audio, and video generation."
      url: "/guides/job-runner/"
      link: "Automation"
terminal:
  eyebrow: "At home in your terminal"
  title: "Describe it, then pick a command."
  description: "Run or refine a suggested command."
  command: 'term-llm exec "list files"'
  options:
    - command: "ls"
      explanation: "List files and directories in the current directory."
    - command: "ls -lt"
      explanation: "Sort by modification time, newest first."
    - command: "find . -maxdepth 1 -type f"
      explanation: "List only regular files in the current directory, including hidden files."
  note: "↑/↓ to choose, i for info, Enter to run. Illustrative suggestions."
workflows:
  title: "Things to try first."
  items:
    - title: "Explore a codebase"
      command: 'term-llm chat @codebase'
      url: "/guides/agents/"
    - title: "Review a diff"
      command: 'term-llm ask @reviewer "review the staged changes"'
      url: "/guides/agents/#built-in-agents"
    - title: "Implement a fix"
      command: 'term-llm chat @developer'
      url: "/guides/file-editing/"
control:
  title: "You decide what agents can do."
  items:
    - title: "Approval modes"
      text: "Approve actions yourself, or let a Guardian model review them in auto mode."
      url: "/reference/built-in-tools/#approval-modes"
    - title: "Know where context goes"
      text: "Hosted models see what you send. To stay fully local, use local models and check what your tools and search call."
      url: "/getting-started/providers-and-setup/#use-a-local-model"
    - title: "Usage tracking"
      text: "Tokens and estimated cost, by provider and model."
      url: "/reference/usage-tracking/"
install:
  title: "Install and ask a first question."
  description: "The browser workspace is included."
  mac_download: "https://term-llm.com/mac/download"
  homebrew: "brew install term-llm/tap/term-llm"
  shell: "curl -fsSL https://raw.githubusercontent.com/term-llm/term-llm/main/install.sh | sh"
  powershell: "irm https://raw.githubusercontent.com/term-llm/term-llm/main/install.ps1 | iex"
  trial: 'term-llm ask "Explain git rebase in three sentences"'
  caveat: "Set OPENROUTER_API_KEY to use OpenRouter’s free models, or pick another provider during setup. Using the Mac app? Ask in its window instead."
community:
  eyebrow: "Community"
  title: "Blog and forum"
  items:
    - title: "Blog"
      icon: "blog"
      text: "Releases and write-ups on how term-llm works."
      url: "https://blog.term-llm.com/"
    - title: "Discuss"
      icon: "discuss"
      text: "Questions, setups, and ideas."
      url: "https://discuss.term-llm.com/"
---
