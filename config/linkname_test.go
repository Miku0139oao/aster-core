package config_test

// Parsing a whole configuration calls temporaryUpdateGeneral, which hub/executor
// provides through linkname. The external test package can import it without an
// import cycle, and that is enough for every test in this directory.
import _ "github.com/Miku0139oao/aster-core/hub/executor"
