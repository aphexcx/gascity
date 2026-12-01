package main

// mailFIONREAD is FIONREAD from <sys/filio.h>, _IOR('f', 127, int), which
// x/sys/unix does not export for darwin.
const mailFIONREAD = 0x4004667f
