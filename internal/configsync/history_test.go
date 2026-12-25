package configsync

import "testing"

// The texts are what Git 2.47 and OpenSSH 10.0 print under LC_ALL=C.
func TestFetchFailureClasses(t *testing.T) {
	for text, want := range map[string]string{
		"ssh: connect to host 127.0.0.1 port 1: Connection refused\nfatal: Could not read from remote repository.":            "network",
		"ssh: Could not resolve hostname git.invalid: Name or service not known":                                              "network",
		"fatal: unable to access 'https://git.invalid/x/': Could not resolve host: git.invalid":                               "network",
		"fatal: unable to connect to 127.0.0.1:\n127.0.0.1[0: 127.0.0.1]: errno=Connection refused":                           "network",
		"user@git.invalid: Permission denied (publickey).\nfatal: Could not read from remote repository.":                     "auth",
		"fatal: could not read Username for 'https://git.invalid': terminal prompts disabled":                                 "auth",
		"sign_and_send_pubkey: signing failed for ED25519 \"k\" from agent: agent refused operation\nu@h: Permission denied":  "key-locked",
		"No ED25519 host key is known for git.invalid and you have requested strict checking.\nHost key verification failed.": "host-key",
		"ERROR: Repository not found.\nfatal: Could not read from remote repository.":                                         "other",
	} {
		if got := FetchFailure(text); got != want {
			t.Errorf("%q is %s, want %s", text, got, want)
		}
	}
}

func TestHistoryLogDropsACutTrailer(t *testing.T) {
	record := "c\x00p q\x001700000000\x00subject\x00owner"
	for _, test := range []struct {
		output string
		cut    bool
		want   string
	}{{record, false, "owner"}, {record, true, ""}, {record + "\x00d", true, "owner"}} {
		commits := parseHistoryLog([]byte(test.output), test.cut)
		if len(commits) != 1 || commits[0].WriterHostID != test.want || commits[0].parent != "p" || commits[0].Subject != "subject" {
			t.Errorf("%q cut=%t: %+v", test.output, test.cut, commits)
		}
	}
}

func TestParseSourcePath(t *testing.T) {
	for path, want := range map[string]SourcePath{
		"subyard-config.json":                          {Scope: "manifest"},
		"shared/config.env":                            {Scope: "shared"},
		"hosts/h/config.env":                           {Scope: "host", HostID: "h"},
		"hosts/h/overrides/agents/claude/a.md":         {Scope: "host", HostID: "h", Asset: "claude/a.md"},
		"hosts/h/yards/y/config.env":                   {Scope: "yard", HostID: "h", Yard: "y"},
		"hosts/h/yards/y/overrides/agents/claude/a.md": {Scope: "yard", HostID: "h", Yard: "y", Asset: "claude/a.md"},
	} {
		if got, managed := ParseSourcePath(path); !managed || got != want {
			t.Errorf("%s: %+v %t", path, got, managed)
		}
	}
	for _, path := range []string{"", "README.md", "config.env", "shared", "shared/other", "shared/overrides/agents", "hosts/h", "hosts/../config.env",
		"hosts/h/yards/config.env", "hosts/h/yards/y", "hosts/h/yards/y/z/config.env", "shared/overrides/agents/secrets/x"} {
		if got, managed := ParseSourcePath(path); managed {
			t.Errorf("%s is managed: %+v", path, got)
		}
	}
}
