// Package installer manages one journaled VRChat resolver installation per user.
package installer

import (
	"bytes"
	"debug/pe"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"vrcvh/internal/api"
	"vrcvh/internal/protection"
	"vrcvh/internal/wrapper"
)

//go:embed assets/yt-dlp.exe
var embedded []byte

var errGameRunning = errors.New("close VRChat before changing the resolver")

type Options struct {
	Path, Target, Source, Config, Backend string
	Protect, Force, DryRun                bool
}

type record struct {
	Target     string            `json:"target"`
	Backup     string            `json:"backup"`
	Config     string            `json:"config"`
	Original   string            `json:"original_sha256,omitempty"`
	Wrapper    string            `json:"wrapper_sha256"`
	Client     string            `json:"config_sha256"`
	OwnConfig  bool              `json:"created_config"`
	Protection *protection.State `json:"protection,omitempty"`
}

type Result struct {
	Target    string `json:"target,omitempty"`
	Journal   string `json:"journal"`
	Installed bool   `json:"installed"`
	Protected bool   `json:"protected"`
	Original  bool   `json:"has_original"`
	DryRun    bool   `json:"dry_run"`
	Digest    string `json:"wrapper_sha256,omitempty"`
}

func paths(target string) record {
	dir := filepath.Dir(target)
	return record{Target: target, Backup: filepath.Join(dir, "yt-dlp.original.exe"), Config: filepath.Join(dir, "vrcvh.toml")}
}

func source(path string) ([]byte, error) {
	raw := embedded
	if path != "" {
		var err error
		raw, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	}
	file, err := pe.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("invalid wrapper PE")
	}
	defer file.Close()
	h, ok := file.OptionalHeader.(*pe.OptionalHeader64)
	if !ok || file.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || file.Characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 || file.Characteristics&pe.IMAGE_FILE_DLL != 0 || h.Subsystem != pe.IMAGE_SUBSYSTEM_WINDOWS_CUI || h.AddressOfEntryPoint == 0 {
		return nil, errors.New("expected a Windows x64 console executable")
	}
	for _, s := range file.Sections {
		if s.Characteristics&pe.IMAGE_SCN_MEM_EXECUTE != 0 && h.AddressOfEntryPoint >= s.VirtualAddress && h.AddressOfEntryPoint-s.VirtualAddress < s.Size && uint64(s.Offset)+uint64(s.Size) <= uint64(len(raw)) {
			return raw, nil
		}
	}
	return nil, errors.New("invalid wrapper entry point")
}

func clientConfig(o Options) ([]byte, error) {
	if (o.Config == "") == (o.Backend == "") {
		return nil, errors.New("supply exactly one of --backend and --config")
	}
	var raw []byte
	if o.Config != "" {
		var err error
		raw, err = os.ReadFile(o.Config)
		if err != nil {
			return nil, err
		}
	} else {
		if err := api.ValidateBase(o.Backend); err != nil {
			return nil, err
		}
		raw = fmt.Appendf(nil, "[client]\nquality = \"default\"\n\n[[backends]]\nname = \"default\"\nurl = %q\ntoken_env = \"VRCVH_TOKEN\"\npriority = 0\nconnect_timeout = \"3s\"\n", o.Backend)
	}
	_, err := wrapper.ParseConfig(raw)
	return raw, err
}

func load(path string) (record, string, error) {
	var r record
	sum, err := hashFile(path)
	if err != nil || sum == "" {
		return r, sum, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return r, "", err
	}
	if digest(data) != sum || json.Unmarshal(data, &r) != nil || !filepath.IsAbs(r.Target) || filepath.Clean(r.Target) != r.Target || r.Backup != paths(r.Target).Backup || r.Config != paths(r.Target).Config || len(r.Wrapper) != 64 || len(r.Client) != 64 || (r.Original != "" && len(r.Original) != 64) {
		return r, "", fmt.Errorf("invalid wrapper journal: %s", path)
	}
	resolved, err := destination("", r.Target)
	if err != nil {
		return r, "", err
	}
	if !samePath(resolved, r.Target) {
		return r, "", changed(r.Target)
	}
	return r, sum, nil
}

// Run holds the per-user lock through validation, publication and rollback.
// Status and dry-run do not create even the journal directory or lock file.
func Run(action string, o Options) (out Result, err error) {
	switch action {
	case "install", "status", "update", "repair", "protect", "unprotect", "uninstall":
	default:
		return out, errors.New("unknown wrapper action")
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return out, err
	}
	dir := filepath.Join(base, "vrcvh", "wrapper")
	journal := filepath.Join(dir, "vrchat.json")
	out.Journal = journal
	out.DryRun = o.DryRun
	if !o.DryRun && action != "status" {
		if err = checkGameClosed(); err != nil {
			return out, err
		}
		if err = os.MkdirAll(dir, 0700); err != nil {
			return out, err
		}
		lock := flock.New(journal + ".lock")
		held, e := lock.TryLock()
		if e != nil {
			return out, e
		}
		if !held {
			return out, errors.New("another wrapper operation is in progress")
		}
		defer lock.Unlock()
	}
	r, oldJournal, err := load(journal)
	if err != nil {
		return out, err
	}
	first := oldJournal == ""
	if first && action != "install" {
		if action == "status" {
			return out, nil
		}
		return out, errors.New("VRChat wrapper not installed")
	}
	if action == "install" && (first || o.Path != "" || o.Target != "") {
		path, e := destination(o.Path, o.Target)
		if e != nil {
			return out, e
		}
		if first {
			r = paths(path)
		} else if !samePath(path, r.Target) {
			return out, fmt.Errorf("already installed at %s", r.Target)
		}
	}
	out.Target = r.Target
	current, err := hashFile(r.Target)
	if err != nil {
		return out, err
	}
	protected := r.Protection != nil
	if !first {
		repairing := action == "repair" && !protected && (current == "" || current == r.Original)
		if current != r.Wrapper && !repairing {
			return out, changed(r.Target)
		}
		if protected && !protection.Check(r.Target, *r.Protection) && action != "unprotect" {
			return out, fmt.Errorf("protection changed at %s; unprotect first", r.Target)
		}
		if protected && action == "uninstall" && !o.Force {
			return out, errors.New("unprotect before uninstall or use --force")
		}
	}
	// An unrelated config or backup conflict must not trap a protected file.
	if action != "unprotect" {
		if err = verify(r.Backup, r.Original); err != nil {
			return out, err
		}
	}
	cfg, err := hashFile(r.Config)
	if err != nil && action != "unprotect" {
		return out, err
	}
	if !first && action != "unprotect" && cfg != r.Client && !(action == "repair" && cfg == "" && r.OwnConfig) {
		return out, changed(r.Config)
	}
	var binary, client []byte
	if action == "install" || action == "update" || action == "repair" {
		binary, err = source(o.Source)
		if err != nil {
			return out, err
		}
		next := digest(binary)
		if first {
			if current == next || current == digest(embedded) {
				return out, fmt.Errorf("wrapper present without journal: %s", r.Target)
			}
			r.Original = current
			r.OwnConfig = cfg == ""
		} else if action != "update" && next != r.Wrapper {
			return out, errors.New("wrapper version differs; use update or specify the installed --source")
		}
		if next == r.Original {
			return out, errors.New("wrapper source matches original")
		}
		r.Wrapper = next
		if action == "install" || cfg == "" || o.Config != "" || o.Backend != "" {
			client, err = clientConfig(o)
			if err != nil {
				return out, err
			}
			sum := digest(client)
			if (cfg != "" && cfg != sum) || (!first && sum != r.Client) {
				return out, changed(r.Config)
			}
			r.Client = sum
		}
	}
	wantProtection := action == "protect" || o.Protect || (protected && action != "unprotect" && action != "uninstall")
	out.Installed = action != "uninstall"
	out.Protected = wantProtection
	out.Original = r.Original != ""
	out.Digest = r.Wrapper
	if action == "status" || o.DryRun {
		return out, nil
	}
	replace := current != r.Wrapper || action == "uninstall"
	if !replace && cfg == r.Client && protected == wantProtection {
		return out, nil
	}
	var tx transaction
	defer tx.finish(&err)
	if protected && (replace || !wantProtection) {
		if err = protection.Restore(r.Target, *r.Protection); err != nil {
			return out, err
		}
		tx.undo = append(tx.undo, func() error { _, e := protection.Set(r.Target); return e })
		r.Protection = nil
	}
	if action == "uninstall" {
		if r.OwnConfig {
			if err = tx.replace(r.Config, r.Client, "", ""); err != nil {
				return out, err
			}
		}
		if r.Original == "" {
			err = tx.replace(r.Target, current, "", "")
		} else {
			err = tx.replace(r.Target, current, r.Backup, r.Original)
			if err == nil {
				tx.undo = append(tx.undo, func() error { return os.Link(r.Target, r.Backup) })
			}
		}
		if err != nil {
			return out, err
		}
		return out, tx.replace(journal, oldJournal, "", "")
	}
	if first && current != "" {
		if err = tx.link(r.Target, r.Backup, current); err != nil {
			return out, err
		}
	}
	if cfg == "" && client != nil {
		if err = tx.write(r.Config, "", client, 0600); err != nil {
			return out, err
		}
	}
	if replace {
		if err = tx.write(r.Target, current, binary, 0755); err != nil {
			return out, err
		}
	}
	if wantProtection && r.Protection == nil {
		state, e := protection.Set(r.Target)
		if e != nil {
			return out, e
		}
		tx.undo = append(tx.undo, func() error { return protection.Restore(r.Target, state) })
		r.Protection = &state
	}
	data, err := json.Marshal(r)
	if err != nil {
		return out, err
	}
	return out, tx.write(journal, oldJournal, data, 0600)
}
