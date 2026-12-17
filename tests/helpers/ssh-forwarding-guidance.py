#!/usr/bin/env python3
"""Check the security properties communicated by the guide and opt-in plan."""
from pathlib import Path
import re
import sys

guide_or_baseline, *opt_in = map(Path, sys.argv[1:])
if opt_in:
    def items(path):
        return {line.strip().removeprefix('• ') for line in path.read_text().splitlines()
                if line.lstrip().startswith('• ')}

    text = ' '.join(items(opt_in[0]) - items(guide_or_baseline))
else:
    guide = guide_or_baseline.read_text()
    section = re.search(r'^## SSH credentials\s*\n(.*?)(?=^#{1,2} |\Z)', guide, re.M | re.S)
    assert section, 'security guide is missing its SSH credentials section'
    text = section[1]

text = re.sub(r'\s+', ' ', text.lower())
topics = {
    'write access during the session': (r'git push|writ\w+ access|write.enabled', r'host', r'active|session|connected'),
    'use by other processes': (r'any|other', r'process', r'agent|socket'),
    'private key stays outside the yard': (r'no private key|private keys? (?:stay|remain|never|are not|is not)',),
    'approval rules are not a security boundary': (r'ask.rules|approv\w+|confirm\w+',
                                                  r'not (?:a |an )?(?:security|isolation) boundary|cannot (?:isolate|enforce)'),
}
for topic, patterns in topics.items():
    assert all(re.search(pattern, text) for pattern in patterns), f'SSH forwarding guidance omits {topic}'
