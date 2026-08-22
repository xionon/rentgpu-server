//go:build linux

package main

import "syscall"

// childCredential runs llama.cpp under a distinct unprivileged UID so it cannot
// read the supervisor's environment through /proc, nor the tailnet node keys in
// the state directory. Env filtering alone leaves both readable when the two
// processes share a UID.
func childCredential(uid, gid uint32) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uid, Gid: gid, NoSetGroups: true},
	}
}
