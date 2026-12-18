#!/usr/bin/env python3
# A Docker stand-in for the OpenLIT guest cleanup: objects live in the JSON
# file $FAKE_DOCKER (default /var/tmp/subyard-openlit-fake-docker.json) and every
# removal is logged there.
import json, os, sys
path = os.environ.get('FAKE_DOCKER', '/var/tmp/subyard-openlit-fake-docker.json')
state = json.load(open(path))
args = sys.argv[1:]
def save():
    json.dump(state, open(path, 'w'))
def value(flag):
    return args[args.index(flag) + 1]
if args[0] == 'info':
    sys.exit(0 if state['running'] else 1)
if args[:2] == ['ps', '-aq']:
    kind, wanted = value('--filter').split('=', 1)
    for item in state['containers']:
        if (kind == 'ancestor' and item['image'] == wanted) or (kind == 'label' and item['project'] == wanted.split('=', 1)[1]):
            print(item['id'])
elif args[:2] == ['volume', 'ls']:
    print('\n'.join(state['volumes']))
elif args[:2] == ['image', 'ls']:
    for ref, identity in state['images'].items():
        repository, _, digest = ref.partition('@')
        repository, _, tag = repository.partition(':')
        print('|'.join([repository, tag or '<none>', digest or '<none>', identity]))
elif args[:2] == ['rm', '-f']:
    state['containers'] = [item for item in state['containers'] if item['id'] != args[2]]
elif args[:2] == ['volume', 'rm']:
    state['volumes'].remove(args[2])
elif args[:2] == ['image', 'rm']:
    del state['images'][args[2]]
else:
    sys.exit(3)
if args[0] in ('rm', 'volume', 'image') and args[1] in ('-f', 'rm'):
    state['log'].append(' '.join(args))
    save()
