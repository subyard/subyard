package testkit

import (
	"os"
	"path/filepath"
	"testing"
)

// CredentialLedgerGit installs dir/git, a git that reports every credential
// record in a ledger checkout as committed and does nothing else, and returns
// its path for SUBYARD_GIT_BIN.
func CredentialLedgerGit(t testing.TB, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "git")
	WriteFile(t, path, []byte(`#!/bin/sh
while [ "$1" = -C ] || [ "$1" = -c ]; do [ "$1" = -C ] && cd "$2"; shift 2; done
case "$1" in
    rev-parse) find records -name '*.json' 2>/dev/null | sort | cksum ;;
    ls-tree) find records -name '*.json' 2>/dev/null ;;
esac
`), 0o700)
	return path
}

// FakeSOPS installs a SOPS that "encrypts" a payload as readable base64 and,
// like SOPS, decrypts it only with the key file of one of its recipients.
func FakeSOPS(t testing.TB, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	WriteFile(t, path, []byte(`#!/usr/bin/env python3
import base64,json,os,sys
args=sys.argv[1:]
with open(args[-1]) as f: doc=json.load(f)
if args[0]=='encrypt':
    doc['payload']='ENC['+base64.b64encode(doc['payload'].encode()).decode()+']'
    recipients=args[args.index('--age')+1].split(',')
    doc['sops']={'age':[{'recipient':r,'enc':'fixture'} for r in recipients],'mac':'fixture'}
else:
    with open(os.environ['SOPS_AGE_KEY_FILE']) as f: key=f.read().strip()
    if not key.startswith('FAKE:') or key[5:] not in [item['recipient'] for item in doc['sops']['age']]:
        sys.exit('no identity matched any of the recipients')
    doc['payload']=base64.b64decode(doc['payload'][4:-1]).decode()
    del doc['sops']
print(json.dumps(doc))
`), 0o700)
}
