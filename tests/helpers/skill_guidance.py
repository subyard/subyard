"""Read shell fences, inline code and guide links from shipped skills."""
import re
from urllib.parse import urlsplit


def examples(body):
    fences = r'^\x60{3}(?:sh|bash|shell)\s*\n(.*?)^\x60{3}\s*$'
    for block in re.findall(fences, body, re.M | re.S):
        yield from filter(str.strip, block.splitlines())
    yield from re.findall(r'(?<!\x60)\x60([^\x60\n]+)\x60(?!\x60)', re.sub(fences, '', body, flags=re.M | re.S))


def require_guide(body, document, anchor):
    for destination in re.findall(r'\]\(([^)\s]+)\)', body):
        link = urlsplit(destination)
        parts = link.path.strip('/').split('/')
        if (link.scheme == 'https' and link.netloc == 'github.com' and link.fragment == anchor
                and len(parts) == 6 and [part.lower() for part in parts[:2]] == ['subyard', 'subyard']
                and parts[2] == 'blob' and parts[3] and parts[4:] == ['docs', document]):
            return
    raise AssertionError(f'skill must link to the Subyard guide docs/{document}#{anchor}')
