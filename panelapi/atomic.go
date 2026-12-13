package panelapi

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func syncParent(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func rewriteAtomic(path string, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = write(f); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncParent(path)
}
func writeFileAtomicSync(path string, b []byte) error {
	return rewriteAtomic(path, func(w io.Writer) error { _, err := w.Write(b); return err })
}
func writeJSON(path string, v any) error {
	return rewriteAtomic(path, func(w io.Writer) error { return json.NewEncoder(w).Encode(v) })
}
func WriteEnvTokenFile(path, token string) error {
	if token == "" || strings.ContainsAny(token, " \t\r\n\x00\"'$`;\\") {
		return fmt.Errorf("invalid panel token")
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var b strings.Builder
	found := false
	for line := range strings.SplitAfterSeq(string(data), "\n") {
		k, _, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.TrimSpace(strings.TrimPrefix(k, "export ")) == "PANEL_TOKEN" {
			if !found {
				b.WriteString("PANEL_TOKEN=" + token + "\n")
			}
			found = true
			continue
		}
		b.WriteString(line)
	}
	if !found {
		if len(data) > 0 && data[len(data)-1] != '\n' {
			b.WriteByte('\n')
		}
		b.WriteString("PANEL_TOKEN=" + token + "\n")
	}
	return writeFileAtomicSync(path, []byte(b.String()))
}
