---
name: subyard-user-skills
description: Switch a skill from this yard's user skill sources off or on, or list which are on. Use when the user wants to disable, enable or list skills inside a Subyard yard.
---

# User skills

```sh
command="$HOME/.local/share/subyard-user-skills/subyard.local/user-skills/guest.sh"
bash "$command" list
bash "$command" disable NAME
bash "$command" enable NAME
```

Run it as the yard's developer. The choice covers every coding agent of this yard and survives updates.
New agent sessions see the change; a running session usually keeps its skill list. Shipped `subyard-*`
skills and Claude Code agent definitions cannot be switched.
