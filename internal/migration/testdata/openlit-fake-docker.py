#!/usr/bin/env python3
# A Docker stand-in for the OpenLIT guest cleanup. It answers only the cleanup's
# own calls, from objects in the JSON file $FAKE_DOCKER (default
# /var/tmp/subyard-openlit-fake-docker.json), and logs every removal there.
# Every other call goes to the real Docker later on PATH, so a guest that has
# Docker keeps working while this stands in front of it.
import json, os, sys
path = os.environ.get('FAKE_DOCKER', '/var/tmp/subyard-openlit-fake-docker.json')
args = sys.argv[1:]
real = next((os.path.join(directory, 'docker') for directory in os.environ.get('PATH', '').split(':')
             if directory and os.access(os.path.join(directory, 'docker'), os.X_OK)
             and os.path.realpath(os.path.join(directory, 'docker')) != os.path.realpath(__file__)), None)


def passthrough():
    if real is None:
        sys.exit(3)
    os.execv(real, ['docker', *args])


state = json.load(open(path))
shape = args[:2]
if args == ['info', '--format', '{{.ID}}']:
    if real is not None:
        passthrough()
    sys.exit(0 if state['running'] else 1)
elif shape == ['ps', '-aq'] and len(args) == 4 and args[2] == '--filter' and args[3].startswith(('label=com.docker.compose.project=', 'ancestor=')):
    kind, wanted = args[3].split('=', 1)
    for item in state['containers']:
        if (kind == 'ancestor' and item['image'] == wanted) or (kind == 'label' and item['project'] == wanted.split('=', 1)[1]):
            print(item['id'])
elif args[:4] == ['network', 'ls', '-q', '--filter'] and len(args) == 5 and args[4].startswith('label=com.docker.compose.project='):
    for item in state.get('networks', []):
        if item['project'] == args[4].split('=', 2)[2]:
            print(item['id'])
elif args == ['volume', 'ls', '-q']:
    print('\n'.join(state['volumes']))
elif shape == ['image', 'ls'] and args[2:5] == ['--digests', '--no-trunc', '--format']:
    # Like Docker, the digest column is filled only with --digests.
    for ref, identity in state['images'].items():
        repository, _, digest = ref.partition('@')
        repository, _, tag = repository.partition(':')
        print('|'.join([repository, tag or '<none>', digest or '<none>', identity]))
elif shape == ['rm', '-f'] and any(item['id'] == args[2] for item in state['containers']):
    state['containers'] = [item for item in state['containers'] if item['id'] != args[2]]
elif shape == ['network', 'rm'] and any(item['id'] == args[2] for item in state.get('networks', [])):
    state['networks'] = [item for item in state['networks'] if item['id'] != args[2]]
elif shape == ['volume', 'rm'] and args[2] in state['volumes']:
    state['volumes'].remove(args[2])
elif shape == ['image', 'rm'] and args[2] in state['images']:
    del state['images'][args[2]]
else:
    passthrough()
if shape in (['rm', '-f'], ['network', 'rm'], ['volume', 'rm'], ['image', 'rm']):
    state['log'].append(' '.join(args))
    json.dump(state, open(path, 'w'))
