package main

import "golang.org/x/sys/unix"

// mailFIONREAD is Linux's FIONREAD, which x/sys/unix exports as TIOCINQ.
const mailFIONREAD = unix.TIOCINQ
