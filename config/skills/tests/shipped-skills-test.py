#!/usr/bin/env python3
"""Check byte budgets and GitHub blob links in the shipped skill inventory."""
import json
from pathlib import Path
import re
import subprocess
import sys
from urllib.parse import unquote, urlsplit

ROOT = Path(__file__).resolve().parents[3]


def heading_slugs(text):
    text = re.sub(r'^ {0,3}(`{3,}|~{3,})[^\n]*\n.*?^ {0,3}\1[ \t]*$', '', text, flags=re.M | re.S)
    slugs = set()
    for heading in re.findall(r'^ {0,3}#{1,6}[ \t]+(.+)$|^([^\n]+)\n {0,3}(?:=+|-+)[ \t]*$', text, re.M):
        title = next(filter(None, heading)).strip().rstrip('#').strip()
        title = re.sub(r'\[([^\]]+)\]\([^)]*\)', r'\1', title)
        slug = re.sub(r'[^\w -]', '', title.lower()).replace(' ', '-')
        unique = slug
        number = 1
        while unique in slugs:
            unique = f'{slug}-{number}'
            number += 1
        slugs.add(unique)
    return slugs


members = json.loads(subprocess.check_output([sys.executable, '-B', str(ROOT/'config/skills/package.py'), 'files', str(ROOT)]))
for name in members:
    if Path(name).name != 'SKILL.md':
        continue
    data = (ROOT / name).read_bytes()
    # The existing bridge protocol reference has its own fixed budget.
    budget = 11 * 1024 if name == 'config/skills/core/subyard-agent-bridge/SKILL.md' else 2600
    assert len(data) <= budget, f'{name} uses {len(data)} bytes (budget {budget})'
    for raw in re.findall(r'https?://github\.com/[^\s`)>]+', data.decode(), re.I):
        link = urlsplit(raw)
        parts = unquote(link.path).lstrip('/').split('/', 4)
        if parts[2:3] != ['blob']:
            continue
        assert len(parts) == 5, f'{name}: malformed blob link {raw}'
        owner, repo, _, ref, relative = parts
        assert (owner.lower(), repo.lower(), ref) == ('subyard', 'subyard', 'master'), f'{name}: {raw}'
        target = (ROOT / relative).resolve()
        assert target.is_relative_to(ROOT) and target.is_file(), f'{name}: missing target for {raw}'
        assert unquote(link.fragment) in heading_slugs(target.read_text()), f'{name}: missing heading for {raw}'
