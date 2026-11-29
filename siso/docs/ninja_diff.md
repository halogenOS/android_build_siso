# Siso Key Differences from Ninja

## Remote execution capabilities

  * **Ninja:** Primarily focuses on local build execution. Ninja supports mainly
      c/cxx remote compiles by integrating with Reclient.
  * **Siso:** Offers extensive support for various remote execution.
      You can find Chromium's remote configurations [here](https://source.chromium.org/chromium/chromium/src/+/main:build/config/siso/).
      The configurations are currently maintained by the Browser Build team.

## Handling of missing output files during restat

  * **Ninja:** May silently ignore missing output files when performing `restat`.
  * **Siso:** Enforces stricter checks. If an output file is missing during `restat`, Siso will fail the build.

## Handling of missing input files during scheduling

  * **Ninja:** May silently ignore missing input files when scheduling build steps.
  * **Siso:** Enforces strict input dependency checks. If an input file is missing when scheduling a build step, Siso will fail the build.

## Targets from special syntax `target^`

  * **Ninja:** Specifies only the first target that contains the source file
      with [target^](https://ninja-build.org/manual.html#_running_ninja:~:text=a%20special%20syntax-,target%5E,-for%20specifying%20a).
      For example, `foo.c^` will specify `foo.o`.
  * **Siso:** Expands `target^` to all the targets that contains the source
      file. For example, `foo.java^` will get expanded to all Java steps that
      use files such as javac, errorprone, turbine etc.
  * **Siso:** For a header file, tries to find one of the source files include the
      header directly. For example, `foo.h^` will be treated as `foo.cc^`.
  * Requested in [crbug.com/396522989](https://crbug.com/396522989)

## Supports `phony_output` rule variable

  * **Ninja:** Doesn't have `phony_output`. But, Android's forked Ninja has a patch for the rule variable. See also [here](https://android.googlesource.com/platform/external/ninja/+/2ddc376cc3c5531db80899ce757861fac7a531b9/doc/manual.asciidoc#819)
  * **Siso:** Supports the variable for Android builds.

## Supports `path_files` build statement variable

  * **Ninja:** Doesn't have `path_files`.
  * **Siso:** A delta build (`-delta_base_dir`, `-delta_dir`) reads `path_files`
      as a space-separated list of input files that contain build paths, spelled
      as paths on a build statement, such as a manifest from which a tool reads
      what to run. For a step in the delta, it writes each listed file into the
      delta dir with the paths of the files of the delta spelled there, and the
      step reads it there. It fails when a step in the delta writes a listed
      file. Other builds ignore the variable.

## Supports `path_roots` build statement variable

  * **Ninja:** Doesn't have `path_roots`.
  * **Siso:** A delta build reads `path_roots` as a space-separated list of
      words that a build path may follow in the files listed in `path_files`,
      such as the placeholder for a sandbox directory into which a tool copies
      build files. In those files it also spells in the delta dir a path that
      belongs to the delta and follows one of these words and a slash. For a
      file that several build statements list, the words of all of them
      apply. Other builds ignore the variable.

## Delta builds

  * **Ninja:** Doesn't have delta builds.
  * **Siso:** `-delta_variables` lists top-level Ninja variables that a later
      build sets to other values. The build fails when the Ninja file does not
      define one of them. A step is in the delta when its command or rspfile
      content refers to one of them, directly or through other bindings, or
      when it reads an output of a step in the delta. A step that the targets
      reach only through validations is in the delta only when it refers to
      one of them or reads an output of another such step in the delta. The
      files that a step reads are its inputs and its recorded deps, or also
      its order-only inputs while it has no recorded deps.
      * A delta build (`-delta_base_dir`, `-delta_dir`) continues from the
        state of the build in the base dir, runs only the steps in the delta
        and writes their outputs into the delta dir. Every other step that the
        targets need has to be current in the base build. When the completed
        last run of the base build prepared this delta build (`-delta_targets`
        with the same targets and delta variables), a source file edited while
        that run ran does not make a step stale, as the run either ran the
        step after the edit or had checked it before. In the second case the
        delta build uses base outputs made from the file before the edit,
        until the base build runs again, and the explain file names the file.
        The check compares the modification time of the file, set by the clock
        that stamped it, with the start and the finish of the run, set by the
        clock of siso, so it relies on both clocks agreeing. When one is not
        current, the delta build fails before any step runs. It lists the
        first step of each chain that the base build has to build, with the
        reason, and the steps whose commands differ from the completed base
        build for a value that is not a delta variable.
      * A step in the delta whose command moves a path above a file from the
        base build reads that file in the delta dir, and the delta build
        copies the file there for the run. Each `-delta_whole_dir_output`
        names an output of a step that also writes undeclared files into the
        parent directory of the output, such as a step that extracts an
        archive next to its output. When the delta build copies such an
        output, it also copies every file and symlink in that directory. It
        first deletes what an earlier delta build left at the place of the
        directory in the delta dir, except what the steps in the delta write.
      * `-delta_input_time=name:layout` makes a delta build set the delta
        variable `name`, before it evaluates the commands, to the newest
        modification time of the files that the steps in the delta read and
        that none of them writes, in UTC and formatted with `layout`, a layout
        of Go `time.Format` that contains the time to the second. Here the
        files that a step reads are its inputs and its recorded deps, or only
        its inputs while it has no recorded deps. Order-only inputs never
        count. siso prints the value and the file it comes from, the one whose
        name sorts first when several files are the newest. When the steps
        read no such file, the variable is unchanged. The flag needs
        `-delta_base_dir`.
      * `-delta_targets` makes a build also build every step outside the delta
        that the targets of the later delta build need.

## Concurrent builds for the same build directory

  * **Ninja:** Allows multiple build invocations to run for the same build
      directory. There can be a race problem.
  * **Siso:** Locks the build directory so that other build invocations would
      wait until the current invocation to finish.

## Handling of depfile parse error

  * **Ninja:** Ignores a depfile parse error.
  * **Siso:** Fails for a depfile parse error.

## Re-run when inputs/outputs list has changed

 * **Ninja:** re-run when command line changed or inputs is newer than
     outputs.
 * **Siso:** similar with [n2](https://neugierig.org/software/blog/2022/03/n2.html),
     re-run when inputs/outputs list has changed too.

## Inputs modified while a step runs

 * **Ninja:** logs the start time of the command for ordinary edges, and the
     newest output mtime for restat and generator edges, unless a restat edge
     left an output unchanged
     ([build.cc](https://github.com/ninja-build/ninja/blob/v1.13.2/src/build.cc#L915-L948),
     [build_log.cc](https://github.com/ninja-build/ninja/blob/v1.13.2/src/build_log.cc#L90-L109)).
     The next build runs an edge again when an input is newer than the logged
     time ([graph.cc](https://github.com/ninja-build/ninja/blob/v1.13.2/src/graph.cc#L317-L360)).
     Checked against Ninja 1.13.2 on 2026-11-22.
 * **siso:** records, for each output, when the step that generated it
     started, restat and generator steps included, and runs the step again
     when an input is newer than that, so an input modified while the step
     ran makes the next build run it again. For outputs that an older siso
     recorded without the start, siso compares the inputs with the time the
     step finished.

## Absolute paths in include/subninja statements

  * **Ninja:** Allows absolute paths in `include` and `subninja` statements.
  * **Siso:** Rejects absolute paths in `include` and `subninja` statements.
      Use relative paths instead.

## Unsupported features

   Siso may not support Ninja features if they are not used for Chromium
   builds. e.g. [dynamic dependencies](https://ninja-build.org/manual.html#ref_dyndep), `ninja -t browse` etc

