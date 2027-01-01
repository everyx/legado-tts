#include "mili_ffi.h"
#include <stdint.h>

/* Deliberately missing mili_create and other symbols to test recover in bindSymbols. */
uint32_t mili_abi_version(void) { return 1; }
