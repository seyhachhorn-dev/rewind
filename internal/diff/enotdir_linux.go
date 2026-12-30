package diff

import "syscall"

// syscallENOTDIR: looking up "a/b" when "a" is now a regular file fails
// with ENOTDIR, which for diff purposes means "b" is gone.
const syscallENOTDIR = syscall.ENOTDIR
