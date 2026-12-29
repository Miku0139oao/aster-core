//go:build mips || mipsle

package executor

// Downloads may overlap. Parsing, the part that needs memory, is limited
// separately by the resource package.
const concurrentCount = 4
