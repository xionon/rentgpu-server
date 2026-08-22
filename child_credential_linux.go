//go:build linux

package main

import "syscall"

// childCredential runs llama.cpp under a distinct unprivileged UID so it cannot
// read the supervisor's environment through /proc, nor the tailnet node keys in
// the state directory. Env filtering alone leaves both readable when the two
// processes share a UID.
//
// NoSetGroups stays false on purpose. Go then calls setgroups(0, NULL) before
// exec, dropping the supplementary groups the child would otherwise inherit
// from root. Skipping that call leaves the "unprivileged" child holding root's
// group memberships, which gives back much of what the UID change took away.
func childCredential(uid, gid uint32) *syscall.SysProcAttr {
	if uid == 0 && gid == 0 {
		return nil
	}
	return &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uid, Gid: gid},
	}
}
