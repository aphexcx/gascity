# Make reads this file before the Makefile, which has all targets and recipes.
# Here is only which of them wait for one of this Mac's heavy slots, once for
# the whole call: scripts/lib/heavy-slot.sh. `make -f Makefile` goes past it.
#
# In the lists: a build of gc, a vet, a lint, a test suite or a shard of one,
# and what has one of these as a prerequisite. Not in them: formatting, and
# test-pkg or any other test of one named package. The tool ends a run that
# names 10 minutes or less.
HEAVY_SHORT := build install check-self-contained check-native-dependency-surface vet lint lint-%
HEAVY_LONG := check check-all test test-mac test-%-parallel test-cmd-gc-process% \
	test-integration% test-acceptance% test-beads-topology-matrix test-tutorial% \
	test-worker-% test-cover% cover
HEAVY_MINUTES = $(if $(filter $(HEAVY_LONG),$(MAKECMDGOALS)),120,30)

# What is wrong already ends at once and does not wait. A goal that matches a
# pattern above and has no rule goes to the Makefile, where Make refuses it. The
# number of a shard is checked first, by the runner's own check.
HEAVY_LISTED = $(filter $(HEAVY_SHORT) $(HEAVY_LONG),$(or $(MAKECMDGOALS),build))
HEAVY_WITH_RULE = $(if $(HEAVY_LISTED),$(filter $(shell sed -n 's/^\([a-z][^:=]*\):.*/\1/p' Makefile),$(HEAVY_LISTED)))
HEAVY_NUMBERED = $(filter test-cmd-gc-process-shard test-cover-cmdgc-shard,$(MAKECMDGOALS))

# A run below another one has its answer already. Hosted CI has no slots, and
# -n, -q and -t run nothing.
ifeq ($(GITHUB_ACTIONS),true)
export GC_HEAVY_SLOT := none
endif
MAKE_RUNS_NOTHING := $(strip $(foreach flag,n q t,$(findstring $(flag),$(firstword -$(MAKEFLAGS)))))

ifneq ($(GC_HEAVY_SLOT)$(MAKE_RUNS_NOTHING),)
include Makefile
else ifeq ($(HEAVY_WITH_RULE),)
include Makefile
else
.PHONY: $(MAKECMDGOALS) heavy-slot-run
$(or $(MAKECMDGOALS),build): heavy-slot-run
	@:
heavy-slot-run:
	$(if $(HEAVY_NUMBERED),@$(MAKE) --no-print-directory -f Makefile $(HEAVY_NUMBERED:%=check-%))
	@scripts/with-heavy-slot $(HEAVY_MINUTES) -- $(MAKE) --no-print-directory -f Makefile $(MAKECMDGOALS)
endif
