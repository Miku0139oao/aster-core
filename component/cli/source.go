package cli

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"

	C "github.com/Miku0139oao/aster-core/constant"
)

// stdinFile is the configuration file name that stands for standard input.
const stdinFile = "-"

// source is where the configuration comes from.
type source struct {
	// name is shown in messages. It is the path of a configuration file.
	name string
	// isFile is set when the configuration has to be read from the file name.
	// Otherwise content holds it.
	isFile  bool
	content []byte
}

// loadSource selects the configuration source. Standard input and -config are
// read here; a configuration file is only made the current one, because it is
// read again on every reload. The name is also valid when an error is returned.
func loadSource(opts *options, stdin io.Reader) (source, error) {
	switch {
	case opts.configString != "":
		src := source{name: "-config"}
		content, err := base64.StdEncoding.DecodeString(opts.configString)
		if err != nil {
			return src, fmt.Errorf("decode -config: %w", err)
		}
		return src.withContent(content)
	case opts.configFile == stdinFile:
		src := source{name: "stdin"}
		content, err := io.ReadAll(stdin)
		if err != nil {
			return src, fmt.Errorf("read configuration from stdin: %w", err)
		}
		return src.withContent(content)
	}

	path := opts.configFile
	if path != "" {
		path = fromWorkingDir(path)
	} else {
		path = filepath.Join(C.Path.HomeDir(), C.Path.Config())
	}
	C.SetConfig(path)
	return source{name: path, isFile: true}, nil
}

// withContent rejects empty content. The parser would take it for a request to
// read the configuration file.
func (s source) withContent(content []byte) (source, error) {
	if len(content) == 0 {
		return s, fmt.Errorf("configuration from %s is empty", s.name)
	}
	s.content = content
	return s, nil
}

func fromWorkingDir(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	currentDir, _ := os.Getwd()
	return filepath.Join(currentDir, path)
}
