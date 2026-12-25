// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmembed

import (
	"io/fs"
	"maps"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
)

type readErrorFS struct {
	err error
	fstest.MapFS
	path string
}

func (fsys readErrorFS) ReadFile(name string) ([]byte, error) {
	if name == fsys.path {
		return nil, fsys.err
	}
	return fsys.MapFS.ReadFile(name)
}

// readLinkErrorFS fails ReadLink for path.
type readLinkErrorFS struct {
	err error
	fstest.MapFS
	path string
}

func (fsys readLinkErrorFS) ReadLink(name string) (string, error) {
	if name == fsys.path {
		return "", fsys.err
	}
	return fsys.MapFS.ReadLink(name)
}

// readDirErrorFS fails ReadDir for path. It does not embed MapFS, whose Glob
// would bypass ReadDir; os.DirFS has no Glob either.
type readDirErrorFS struct {
	err  error
	fsys fstest.MapFS
	path string
}

func (f readDirErrorFS) Open(name string) (fs.File, error) { return f.fsys.Open(name) }

func (f readDirErrorFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == f.path {
		return nil, f.err
	}
	return f.fsys.ReadDir(name)
}

const hostNetwork = "net:[4026531840]"

// hostProc returns a host-namespace /proc with PID 1 visible plus extra entries.
func hostProc(extra fstest.MapFS) fstest.MapFS {
	fsys := fstest.MapFS{
		"proc/self/ns/pid": {Mode: fs.ModeSymlink, Data: []byte(hostPIDNamespace)},
		"proc/self/ns/net": {Mode: fs.ModeSymlink, Data: []byte(hostNetwork)},
		"proc/1/ns/net":    {Mode: fs.ModeSymlink, Data: []byte(hostNetwork)},
		"proc/1/comm":      {Data: []byte("systemd\n")},
	}
	maps.Copy(fsys, extra)
	return fsys
}

func checkErr(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want it to contain %q", err, want)
	}
}

func TestCheckOtherEngines(t *testing.T) {
	tests := []struct {
		fsys    fs.FS
		name    string
		wantErr string
	}{
		{name: "host view, no other engine", fsys: hostProc(fstest.MapFS{"proc/7/comm": {Data: []byte("sshd\n")}})},
		{name: "nv-hostengine", fsys: hostProc(fstest.MapFS{"proc/12/comm": {Data: []byte("nv-hostengine\n")}}), wantErr: "nv-hostengine is running (pid 12); set HV_DCGM_ADDRESS to an address that reaches it"},
		{name: "dcgm-exporter", fsys: hostProc(fstest.MapFS{"proc/13/comm": {Data: []byte("dcgm-exporter\n")}}), wantErr: "dcgm-exporter is running (pid 13) and may run its own DCGM engine"},
		{name: "dcgmi", fsys: hostProc(fstest.MapFS{"proc/14/comm": {Data: []byte("dcgmi\n")}}), wantErr: "dcgmi is running (pid 14) and may run its own DCGM engine"},
		{name: "container PID namespace", fsys: fstest.MapFS{
			"proc/self/ns/pid": {Mode: fs.ModeSymlink, Data: []byte("pid:[4026532526]")},
			"proc/1/comm":      {Data: []byte("sh\n")},
		}, wantErr: "outside the host PID namespace (pid:[4026532526]), so another DCGM engine would be invisible; set HV_DCGM_ADDRESS"},
		{name: "namespace unreadable", fsys: fstest.MapFS{"proc/1/comm": {Data: []byte("systemd\n")}}, wantErr: "read the PID namespace"},
		{name: "hidepid hides PID 1", fsys: fstest.MapFS{
			"proc/self/ns/pid": {Mode: fs.ModeSymlink, Data: []byte(hostPIDNamespace)},
			"proc/9/comm":      {Data: []byte("sshd\n")},
		}, wantErr: "cannot see every process"},
		{name: "hidepid denies PID 1", fsys: readErrorFS{err: fs.ErrPermission, path: "proc/1/comm", MapFS: hostProc(nil)}, wantErr: "cannot see every process"},
		{name: "process exited during scan", fsys: hostProc(fstest.MapFS{"proc/9": {Mode: fs.ModeDir}})},
		{name: "process gone during read", fsys: readErrorFS{err: syscall.ESRCH, path: "proc/9/comm", MapFS: hostProc(fstest.MapFS{"proc/9/comm": {Data: []byte("x\n")}})}},
		{name: "malformed comm", fsys: hostProc(fstest.MapFS{"proc/9/comm": {Data: []byte("\xffab\n")}})},
		{name: "own network namespace", fsys: hostProc(fstest.MapFS{"proc/self/ns/net": {Mode: fs.ModeSymlink, Data: []byte("net:[4026532600]")}}), wantErr: "outside the host network namespace (net:[4026532600])"},
		{name: "host network namespace unreadable", fsys: readLinkErrorFS{err: fs.ErrPermission, path: "proc/1/ns/net", MapFS: hostProc(nil)}, wantErr: "read the host network namespace"},
		{name: "comm not readable", fsys: readErrorFS{err: fs.ErrPermission, path: "proc/9/comm", MapFS: hostProc(fstest.MapFS{"proc/9/comm": {Data: []byte("x\n")}})}, wantErr: "read process 9"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkErr(t, CheckOtherEngines(test.fsys), test.wantErr)
		})
	}
}

func TestHostengineEnabled(t *testing.T) {
	enabledIn := func(dir, unit string) fstest.MapFS {
		return fstest.MapFS{"proc/1/root/" + dir + "/multi-user.target.wants/" + unit: {Mode: fs.ModeSymlink, Data: []byte("/usr/lib/systemd/system/" + unit)}}
	}
	wanted := func(unit string) fstest.MapFS { return enabledIn("etc/systemd/system", unit) }
	tests := []struct {
		fsys    fs.FS
		name    string
		wantErr string
	}{
		{name: "no units", fsys: fstest.MapFS{"etc/hostname": {Data: []byte("node\n")}}},
		{name: "enabled only in this process's own root", fsys: fstest.MapFS{"etc/systemd/system/multi-user.target.wants/nvidia-dcgm.service": {Mode: fs.ModeSymlink, Data: []byte("/usr/lib/systemd/system/nvidia-dcgm.service")}}},
		{name: "unit installed but not enabled", fsys: fstest.MapFS{"proc/1/root/usr/lib/systemd/system/nvidia-dcgm.service": {Data: []byte("[Unit]\n")}}},
		{name: "nvidia-dcgm enabled", fsys: wanted("nvidia-dcgm.service"), wantErr: "nvidia-dcgm.service is enabled"},
		{name: "dcgm enabled", fsys: wanted("dcgm.service"), wantErr: "dcgm.service is enabled"},
		{name: "cuda-dcgm enabled", fsys: wanted("cuda-dcgm.service"), wantErr: "cuda-dcgm.service is enabled"},
		{name: "enabled at runtime", fsys: enabledIn("run/systemd/system", "nvidia-dcgm.service"), wantErr: "nvidia-dcgm.service is enabled"},
		{name: "enabled by the vendor", fsys: enabledIn("usr/lib/systemd/system", "nvidia-dcgm.service"), wantErr: "nvidia-dcgm.service is enabled"},
		{name: "enabled by the vendor in lib", fsys: enabledIn("lib/systemd/system", "dcgm.service"), wantErr: "dcgm.service is enabled"},
		{name: "unrelated unit enabled", fsys: wanted("sshd.service")},
		{name: "systemd directory unreadable", fsys: readDirErrorFS{err: fs.ErrPermission, path: "proc/1/root/etc/systemd/system", fsys: wanted("nvidia-dcgm.service")}, wantErr: "read proc/1/root/etc/systemd/system"},
		{name: "wants directory unreadable", fsys: readDirErrorFS{err: fs.ErrPermission, path: "proc/1/root/etc/systemd/system/multi-user.target.wants", fsys: wanted("sshd.service")}, wantErr: "read proc/1/root/etc/systemd/system/multi-user.target.wants"},
		{name: "runtime directory unreadable", fsys: readDirErrorFS{err: fs.ErrPermission, path: "proc/1/root/run/systemd/system", fsys: wanted("sshd.service")}, wantErr: "read proc/1/root/run/systemd/system"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkErr(t, HostengineEnabled(test.fsys), test.wantErr)
		})
	}
}
