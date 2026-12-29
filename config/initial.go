package config

import (
	"fmt"
	"os"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
)

// Init prepare necessary files
func Init(dir string) error {
	// initial homedir
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			return fmt.Errorf("can't create config directory %s: %s", dir, err.Error())
		}
	}

	// initial config.yaml
	if _, err := os.Stat(C.Path.Config()); os.IsNotExist(err) {
		log.Infoln("Can't find config, create a initial config file")
		f, err := os.OpenFile(C.Path.Config(), os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return fmt.Errorf("can't create file %s: %s", C.Path.Config(), err.Error())
		}
		if _, err := f.Write([]byte(`mixed-port: 7890`)); err != nil {
			_ = f.Close()
			_ = os.Remove(C.Path.Config())
			return fmt.Errorf("can't write file %s: %s", C.Path.Config(), err.Error())
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(C.Path.Config())
			return fmt.Errorf("can't close file %s: %s", C.Path.Config(), err.Error())
		}
	}

	return nil
}
