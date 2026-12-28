#include "textflag.h"

TEXT sandboxInit<>(SB),NOSPLIT,$0-0
	JMP	sandbox_init(SB)

GLOBL	·sandboxInitAddress(SB), RODATA, $8
DATA	·sandboxInitAddress(SB)/8, $sandboxInit<>(SB)
