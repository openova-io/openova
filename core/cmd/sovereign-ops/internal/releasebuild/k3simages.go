package releasebuild

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// k3sImagesDir holds, per k3s version, the list of images its release
// publishes: those k3s itself starts, which no chart and no manifest names.
const k3sImagesDir = "infra/providers/_shared/k3s-images"

// k3sVersionDefault is the k3s version a provider pack installs: the default of
// its variable k3s_version.
var k3sVersionDefault = regexp.MustCompile(`(?m)^variable "k3s_version" \{\n(?:[^}\n].*\n|\n)*?  default\s*=\s*"([^"]+)"`)

// k3sImages are the images that k3s itself starts on a node of each provider
// pack: its cluster DNS, its metrics server and the pause image of every Pod. A
// node that boots without the archive of them on its disk asks the registry of
// its installation, so the release lists them. A pack whose version has no list
// gives a problem.
func k3sImages(tree string) (images []found, problems []string, err error) {
	packs, err := providerPackDirs(tree)
	if err != nil {
		return nil, nil, err
	}
	for _, dir := range packs {
		file := filepath.Join(dir, "variables.tf")
		where := filepath.ToSlash(strings.TrimPrefix(file, filepath.Clean(tree)+string(filepath.Separator)))
		b, err := os.ReadFile(file) // #nosec G304 -- a file of the extracted source tree
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		if !strings.Contains(string(b), `variable "k3s_version"`) {
			continue
		}
		version := k3sVersionDefault.FindSubmatch(b)
		if version == nil {
			problems = append(problems, where+": variable k3s_version has no default, so the images of its k3s are not known")
			continue
		}
		list := k3sImagesDir + "/" + string(version[1]) + ".txt"
		text, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(list))) // #nosec G304 -- a file of the extracted source tree
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: installs k3s %s, whose images %s should list: %v", where, version[1], list, errors.Unwrap(err)))
			continue
		}
		n := len(images)
		for _, line := range strings.Split(string(text), "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				images = append(images, found{value: line, where: list})
			}
		}
		if len(images) == n {
			problems = append(problems, where+": installs k3s "+string(version[1])+", but "+list+" names no image")
		}
	}
	return images, problems, nil
}
