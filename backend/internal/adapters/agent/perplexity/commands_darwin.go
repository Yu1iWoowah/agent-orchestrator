//go:build darwin

package perplexity

import (
	"bytes"
	"encoding/binary"
	"os"

	"golang.org/x/sys/unix"

	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
)

func localProcesses() ([]localProcess, error) {
	entries, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, errors.Errorf("perplexity: list session commands: %w", err)
	}
	var processes []localProcess
	for i := range entries {
		pid := int(entries[i].Proc.P_pid)
		data, err := unix.SysctlRaw("kern.procargs2", pid)
		if err != nil {
			continue
		}
		if args, environ, ok := parseProcArgs(data); ok {
			processes = append(processes, localProcess{pid: pid, args: args, environ: environ})
		}
	}
	return processes, nil
}

// parseProcArgs reads macOS's KERN_PROCARGS2 block: argc, the executable path, NUL padding, the arguments, the environment.
func parseProcArgs(data []byte) (args, environ []string, ok bool) {
	if len(data) < 4 {
		return nil, nil, false
	}
	argc := int(binary.LittleEndian.Uint32(data))
	_, rest, found := bytes.Cut(data[4:], []byte{0})
	fields := nulFields(bytes.TrimLeft(rest, "\x00"))
	if !found || argc < 1 || argc > len(fields) {
		return nil, nil, false
	}
	return fields[:argc], fields[argc:], true
}
