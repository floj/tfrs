package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/hashicorp/terraform-config-inspect/tfconfig"
)

const allMarker = "<all>"

var (
	version = "dev"
	commit  = "-"
	date    = "-"
)

type ModulesManifest struct {
	BaseDir string
	Modules []struct {
		Key string
		Dir string
	}
}

func (mm *ModulesManifest) FindDir(key string) string {
	for _, m := range mm.Modules {
		if m.Key == key {
			return filepath.Join(mm.BaseDir, m.Dir)
		}
	}
	return ""
}

func loadManifest(rootDir string) (*ModulesManifest, error) {
	path := filepath.Join(rootDir, ".terraform/modules/modules.json")
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("could not load manifest file '%s': %w", path, err)
	}
	defer f.Close()
	var m ModulesManifest
	err = json.NewDecoder(f).Decode(&m)
	if err != nil {
		return nil, fmt.Errorf("could not decode manifest file '%s': %w", path, err)
	}
	m.BaseDir = rootDir
	return &m, nil
}

func getResourcesFromManifest(dir, prefix string, mm *ModulesManifest, depth, maxDepth int) []string {
	if depth > maxDepth {
		return []string{}
	}

	module, diags := tfconfig.LoadModule(dir)
	if diags.HasErrors() {
		fmt.Fprintln(os.Stderr, diags)
	}

	modules := make([]string, 0, len(module.ModuleCalls))
	for _, v := range module.ModuleCalls {
		name := prefix + "module." + v.Name
		modules = append(modules, name)

		key := strings.ReplaceAll(name, "module.", "")
		dir := mm.FindDir(key)
		if dir == "" {
			fmt.Fprintf(os.Stderr, "No source dir found for %s\n", key)
			continue
		}

		submodules := getResourcesFromManifest(dir, name+".", mm, depth+1, maxDepth)
		modules = append(modules, submodules...)
	}

	resources := make([]string, 0, len(module.ManagedResources))
	for _, v := range module.ManagedResources {
		resources = append(resources, prefix+v.Type+"."+v.Name)
	}

	sort.Strings(modules)
	sort.Strings(resources)

	names := make([]string, 0, len(modules)+len(resources))
	names = append(names, resources...)
	names = append(names, modules...)
	return names
}

func hasFZF() bool {
	path, err := exec.LookPath("fzf")
	if err != nil {
		return false
	}
	return path != ""
}

func normalize(a []string) []string {
	n := make([]string, 0, len(a))
	for _, e := range a {
		s := strings.TrimSpace(e)
		if s == "" {
			continue
		}
		n = append(n, s)
	}
	return n
}

func getEnv(key string, defaultValue string) string {
	value, exists := os.LookupEnv(key)
	if !exists {
		return defaultValue
	}
	return value
}

func getEnvInt(key string, defaultValue int) int {
	value, exists := os.LookupEnv(key)
	if !exists {
		return defaultValue
	}
	i, err := strconv.Atoi(value)
	if err != nil {
		return defaultValue
	}
	return i
}

func getEnvBool(key string, defaultValue bool) bool {
	value, exists := os.LookupEnv(key)
	if !exists {
		return defaultValue
	}
	// check truthyness
	lower := strings.ToLower(value)
	if lower == "true" || lower == "1" || lower == "yes" {
		return true
	}
	if lower == "false" || lower == "0" || lower == "no" {
		return false
	}
	return defaultValue
}

// errCancelled indicates the user aborted the fzf selection (e.g. Esc or Ctrl-C).
var errCancelled = errors.New("selection cancelled")

func fzfArgs(query string) []string {
	args := []string{"-m", "--cycle", fmt.Sprintf("--preview=%s --preview {+}", os.Args[0])}
	if query != "" {
		args = append(args, "--query="+query)
	}
	return args
}

func pickResources(names []string, query string) ([]string, error) {
	in := bytes.Buffer{}
	in.WriteString(allMarker)
	for _, n := range names {
		in.WriteByte('\n')
		in.WriteString(n)
	}

	buf := bytes.Buffer{}
	cmd := exec.Command("fzf", fzfArgs(query)...)
	cmd.Stdin = &in
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		// fzf exits with 130 when the user cancels (Esc/Ctrl-C) and 1 when
		// there is no match/selection. Treat both as a clean cancellation.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			switch exitErr.ExitCode() {
			case 1, 130:
				return nil, errCancelled
			}
		}
		return nil, err
	}
	return strings.Split(buf.String(), "\n"), nil
}

func printPreview(s []string) {
	sorted := make([]string, len(s))
	copy(sorted, s)
	sort.Strings(sorted)
	for _, e := range sorted {
		fmt.Println(e)
	}
}

func main() {
	listOnly := flag.Bool("list", getEnvBool("TFRS_LIST_ONLY", false), "just list the (prefixed) resources, one per line")
	chdir := flag.String("chdir", getEnv("TFRS_CHDIR", "."), "lookup resources from this directory")
	tfBin := flag.String("tf-bin", getEnv("TFRS_TF_BIN", "terraform"), "path to the terraform/open tofu binary")
	maxDepth := flag.Int("depth", getEnvInt("TFRS_MAX_DEPTH", 0), "how many levels to descend into submodules")
	prefix := flag.String("prefix", getEnv("TFRS_PREFIX", ""), "add as a prefix before each selected entry")
	query := flag.String("query", getEnv("TFRS_QUERY", ""), "initial search query for fzf")
	execCmd := flag.String("exec", getEnv("TFRS_EXEC_CMD", ""), "if set, executes the command using all args and passes the selected, prefixed resources")
	preview := flag.Bool("preview", getEnvBool("TFRS_PREVIEW", false), "used internally to create content of the preview window")
	useTfState := flag.Bool("use-state", getEnvBool("TFRS_USE_STATE", false), "use `terraform state list` to determine the available resources")

	flag.CommandLine.MarkHidden("preview")
	showVer := flag.Bool("version", false, "print version information")
	flag.Parse()

	if *showVer {
		fmt.Printf("tfrs %s (commit %s, built at %s)", version, commit, date)
		os.Exit(0)
	}

	if *preview {
		printPreview(flag.Args())
		os.Exit(0)
	}

	if !hasFZF() {
		fmt.Println("fzf not found in path, please install it. See https://github.com/junegunn/fzf")
		os.Exit(1)
	}

	var err error
	bin := ""

	if *execCmd != "" {
		bin, err = exec.LookPath(*execCmd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Could not find %s in PATH: %v", *execCmd, err)
			os.Exit(1)
		}
	}

	resources, err := getResources(*useTfState, *chdir, *maxDepth, *tfBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not load resources: %v", err)
		os.Exit(1)
	}

	resources = cleanupList(resources)

	if len(resources) == 0 {
		fmt.Fprintf(os.Stderr, "No modules or resources found in %s\n", *chdir)
		os.Exit(1)
	}

	if *listOnly {
		for _, r := range resources {
			fmt.Printf("%s%s\n", *prefix, r)
		}
		os.Exit(0)
	}

	selected, err := pickResources(resources, *query)
	if err != nil {
		if errors.Is(err, errCancelled) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	selected = normalize(selected)

	for i := 0; i < len(selected); i++ {
		if selected[i] == allMarker {
			selected = []string{}
			break
		}
		selected[i] = fmt.Sprintf("%s%s", *prefix, selected[i])
	}

	if *execCmd == "" {
		fmt.Println(strings.Join(selected, " "))
		return
	}

	var args []string
	args = append(args, *execCmd)
	args = append(args, flag.Args()...)
	args = append(args, selected...)

	fmt.Printf("> %s\n", strings.Join(args, " "))
	err = execProcess(bin, args, os.Environ())
	fmt.Fprintf(os.Stderr, "%v", err)
	os.Exit(1)
}

func getResources(useState bool, dir string, maxDepth int, tfBin string) ([]string, error) {
	if useState {
		resources, err := getResourcesFromState(dir, maxDepth, tfBin)
		return resources, err

	}

	manifest, err := loadManifest(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	if manifest == nil {
		manifest = &ModulesManifest{}
	}
	resources := getResourcesFromManifest(dir, "", manifest, 0, maxDepth)
	return resources, nil

}

func getResourcesFromState(dir string, maxDepth int, tfBin string) ([]string, error) {
	buf := bytes.Buffer{}

	tfBinPath, err := exec.LookPath(tfBin)
	if err != nil {
		return nil, fmt.Errorf("could not find %s: %w", tfBin, err)
	}
	cmd := exec.Command(tfBinPath, "-chdir="+dir, "state", "list")
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("could not get terraform state: %w", err)
	}
	return parseStateList(buf.String(), maxDepth), nil
}

// parseStateList turns the output of `terraform state list` into the list of
// selectable targets: every resource plus every (sub)module encountered along
// the way, filtered by maxDepth.
func parseStateList(output string, maxDepth int) []string {
	lines := strings.Split(output, "\n")

	// extract modules from all lines
	modules := map[string]bool{}
	for _, l := range lines {
		parts := strings.Split(l, ".")
		path := []string{}
		for i := 0; i < len(parts); i = i + 2 {
			if !strings.HasPrefix(parts[i], "module") {
				continue
			}
			if i+1 >= len(parts) {
				continue
			}
			path = append(path, parts[i], parts[i+1])
			modules[strings.Join(path, ".")] = true
		}
	}

	// append modules to lines
	for m := range modules {
		lines = append(lines, m)
	}

	// filter by depth
	// name is either:
	// module.<myname>
	// data.<myname>
	// <resource>.<myname>
	// or chains of it like
	// module.<myname>.<module>.<myname>.<resource>.<myname>
	for i := range lines {
		depth := strings.Count(lines[i], ".") / 2
		if depth > maxDepth {
			lines[i] = ""
		}
	}

	return lines
}

func cleanupList(s []string) []string {
	n := make([]string, 0, len(s))
	for _, e := range s {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		n = append(n, e)
	}
	sort.Strings(n)
	return n
}
