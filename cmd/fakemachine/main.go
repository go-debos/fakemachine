// Command fakemachine runs a command, or an interactive shell, inside a
// fakemachine, exposing the requested host volumes, disk images and
// environment variables to it.
package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"strings"

	"al.essio.dev/pkg/shellescape"

	"github.com/docker/go-units"
	"github.com/go-debos/fakemachine"
	"github.com/jessevdk/go-flags"
)

var Version string

type Options struct {
	Backend                string            `short:"b" long:"backend" description:"Virtualisation backend to use" default:"auto"`
	BackendOptions         map[string]string `short:"o" long:"backend-option" description:"Backend specific options (use -o KEY:VALUE syntax)"`
	PrintBackendOptions    bool              `long:"print-backend-options" description:"Print the values used for the backend specific options before running"`
	Volumes                []string          `short:"v" long:"volume" description:"volume to mount"`
	Images                 []string          `short:"i" long:"image" description:"image to add"`
	EnvironVars            map[string]string `short:"e" long:"environ-var" description:"Environment variables (use -e VARIABLE:VALUE syntax)"`
	Memory                 string            `short:"m" long:"memory" description:"Amount of memory for the fakemachine (parsed with human-readable suffix; assumed bytes if no suffix)" default:"2Gb"`
	CPUs                   int               `short:"c" long:"cpus" description:"Number of CPUs for the fakemachine (defaults to number of CPUs on the host)"`
	SectorSize             int               `short:"S" long:"sectorsize" description:"Override image sector size"`
	ScratchSize            string            `short:"s" long:"scratchsize" description:"On-disk scratch space size (with a unit suffix, e.g. 4G); if unset, memory backed scratch space is used"`
	Scratch32BitCompatible bool              `long:"scratch-32bit-compatible" description:"Create the on-disk scratch filesystem so 32-bit programs can list large directories (requires --scratchsize)"`
	ShowBoot               bool              `long:"show-boot" description:"Show boot/console messages from the fakemachine"`
	Quiet                  bool              `short:"q" long:"quiet" description:"Don't show logs from fakemachine or the backend; only print the command's stdout/stderr"`
	Version                bool              `long:"version" description:"Print fakemachine version"`
}

var (
	options Options
	parser  = flags.NewParser(&options, flags.Default)
)

func determineVersionFromBuild() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}

	// Try vcs version first as it will only be set on a local build
	var revision string
	var modified bool
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}

	if revision != "" {
		if modified {
			return revision + "-dirty"
		}

		return revision
	}

	if info.Main.Version != "" {
		return info.Main.Version
	}

	return "unknown"
}

func warnLocalhost(variable string, value string) {
	message := `WARNING: Environment variable %[1]s contains a reference to
		    localhost. This may not work when running from fakemachine.
		    Consider using an address that is valid on your network.`

	if strings.Contains(value, "localhost") ||
		strings.Contains(value, "127.0.0.1") ||
		strings.Contains(value, "::1") {
		fmt.Printf(message, variable)
	}
}

func setupVolumes(m *fakemachine.Machine, options Options) error {
	for _, v := range options.Volumes {
		parts := strings.Split(v, ":")

		switch len(parts) {
		case 1:
			m.AddVolume(parts[0])
		case 2:
			m.AddVolumeAt(parts[0], parts[1])
		default:
			return fmt.Errorf("failed to parse volume: %s", v)
		}
	}

	return nil
}

func setupImages(m *fakemachine.Machine, options Options) error {
	for _, i := range options.Images {
		size := int64(-1)

		// Images are specified as "path[:size]"
		// without a size the image file is expected to already exist
		parts := strings.Split(i, ":")
		switch len(parts) {
		case 1:
			// No size given: expose the existing image as-is (size stays -1).
		case 2:
			var err error
			size, err = units.FromHumanSize(parts[1])
			if err != nil {
				return fmt.Errorf("couldn't parse size %q of image %s: %w", parts[1], parts[0], err)
			}
		default:
			return fmt.Errorf("failed to parse image argument: %s", i)
		}

		l, err := m.CreateImage(parts[0], size)
		if err != nil {
			return fmt.Errorf("failed to create image %s: %w", i, err)
		}

		if !options.Quiet {
			fmt.Printf("Exposing %s as %s\n", parts[0], l)
		}
	}

	return nil
}

func setupEnviron(m *fakemachine.Machine, options Options) {
	// Initialize environment variables map
	EnvironVars := make(map[string]string)

	// These are the environment variables that will be detected on the
	// host and propagated to fakemachine. These are listed lower case, but
	// they are detected and configured in both lower case and upper case.
	environVars := [...]string{
		"http_proxy",
		"https_proxy",
		"ftp_proxy",
		"rsync_proxy",
		"all_proxy",
		"no_proxy",
	}

	// First add variables from host
	for _, e := range environVars {
		lowerVar := strings.ToLower(e) // lowercase not really needed
		lowerVal := os.Getenv(lowerVar)
		if lowerVal != "" {
			EnvironVars[lowerVar] = lowerVal
		}

		upperVar := strings.ToUpper(e)
		upperVal := os.Getenv(upperVar)
		if upperVal != "" {
			EnvironVars[upperVar] = upperVal
		}
	}

	// Then add/overwrite with variables from command line
	for k, v := range options.EnvironVars {
		// Allows the user to unset environ variables with -e
		if v == "" {
			delete(EnvironVars, k)
		} else {
			EnvironVars[k] = v
		}
	}

	// Puts in a format that is compatible with output of os.Environ()
	EnvironString := []string{}
	for k, v := range EnvironVars {
		warnLocalhost(k, v)
		EnvironString = append(EnvironString, fmt.Sprintf("%s=%s", k, v))
	}
	m.SetEnviron(EnvironString) // And save the resulting environ vars on m
}

// createFakemachine creates a machine and configures it from the given options.
func createFakemachine(options Options) (*fakemachine.Machine, error) {
	m, err := fakemachine.NewMachineWithBackend(options.Backend)
	if err != nil {
		//nolint:wrapcheck
		return nil, err
	}

	// Set the options in a fixed order so that, if several are invalid, the
	// same error is reported on every run.
	for _, key := range slices.Sorted(maps.Keys(options.BackendOptions)) {
		if err := m.SetBackendOption(key, options.BackendOptions[key]); err != nil {
			//nolint:wrapcheck
			return nil, err
		}
	}

	m.SetShowBoot(options.ShowBoot)
	m.SetQuiet(options.Quiet)

	if err := setupVolumes(m, options); err != nil {
		return nil, err
	}

	if err := setupImages(m, options); err != nil {
		return nil, err
	}

	setupEnviron(m, options)

	if options.Scratch32BitCompatible && options.ScratchSize == "" {
		return nil, errors.New("--scratch-32bit-compatible requires --scratchsize")
	}

	if options.ScratchSize != "" {
		size, err := units.FromHumanSize(options.ScratchSize)
		if err != nil {
			return nil, fmt.Errorf("couldn't parse --scratchsize %q: %w", options.ScratchSize, err)
		}

		// Use the current working directory as the default scratch file location
		m.SetScratch(size, "")
		m.SetScratchFilesystem32BitCompatible(options.Scratch32BitCompatible)
	}

	// Parse memory
	memsize, err := units.RAMInBytes(options.Memory)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse --memory %q: %w", options.Memory, err)
	}
	memsizeMB := int(memsize / 1024 / 1024)
	if memsizeMB < 256 {
		fmt.Printf("WARNING: Memory size of %dMB is less than recommended minimum 256MB\n", memsizeMB)
	}
	m.SetMemory(memsizeMB)

	if options.CPUs > 0 {
		m.SetNumCPUs(options.CPUs)
	}

	if options.SectorSize > 0 {
		m.SetSectorSize(options.SectorSize)
	}

	return m, nil
}

// printBackendOptions prints the value used for each backend specific option
// supported by the backend of the machine.
func printBackendOptions(m *fakemachine.Machine) error {
	options, err := m.BackendOptions()
	if err != nil {
		//nolint:wrapcheck
		return err
	}

	if len(options) == 0 {
		fmt.Println("The backend does not support any options")

		return nil
	}

	for _, key := range slices.Sorted(maps.Keys(options)) {
		fmt.Printf("Backend option %s: %q\n", key, options[key])
	}

	return nil
}

func main() {
	// append the list of available backends to the commandline argument parser
	opt := parser.FindOptionByLongName("backend")
	opt.Choices = fakemachine.BackendNames()

	args, err := parser.Parse()
	if err != nil {
		var flagsErr *flags.Error
		if errors.As(err, &flagsErr) && flagsErr.Type == flags.ErrHelp {
			os.Exit(0)
		}
		os.Exit(1)
	}

	if options.Version {
		// Use the injected Version from build system if set.
		// Otherwise try to determine the version from the debug info.
		if len(Version) == 0 {
			Version = determineVersionFromBuild()
		}
		fmt.Printf("fakemachine %v\n", Version)

		return
	}

	m, err := createFakemachine(options)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakemachine: couldn't create machine: %v\n", err)
		os.Exit(1)
	}

	if options.PrintBackendOptions {
		if err := printBackendOptions(m); err != nil {
			fmt.Fprintf(os.Stderr, "fakemachine: %v\n", err)
			os.Exit(1)
		}
	}

	command := "/bin/bash"
	if len(args) > 0 {
		command = shellescape.QuoteCommand(args)
	}

	ret, err := m.Run(command)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakemachine: couldn't run machine: %v\n", err)
	}
	os.Exit(ret)
}
