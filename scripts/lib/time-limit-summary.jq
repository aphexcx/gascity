# Closing lines for a `go test -json` run in which a package reached -timeout.
#
# Go ends such a package with a panic, which reads like a failed test. These
# lines keep the two apart: "cut off" only when every failed package reached
# the limit and no test had failed. Without a package at the limit they are
# empty. Arguments: $setting names what chose the limit, $load is the machine's.
def count($number; $noun): "\($number) \($noun)\(if $number == 1 then "" else "s" end)";
def listed: if length > 20 then .[:20] + ["\(length - 20) more"] else . end | join(", ");

reduce inputs as $event (
  {limit: {}, listing: {}, running: {}, cut: {}, ended: {}, failed: [], passed: 0};
  ($event.Package // "") as $package
  | ($event.Output // "") as $output
  | if $event.Action == "output" then
      if $output | contains("panic: test timed out after ") then
        .limit[$package] = ($output | split("panic: test timed out after ")[-1] | rtrimstr("\n"))
      elif $output == "\trunning tests:\n" then .listing[$package] = true
      elif .listing[$package] and ($output | startswith("\t\t")) then
        .running[$package] += [$output[2:] | rtrimstr("\n")]
      elif .listing[$package] then .listing[$package] = false
      # Only a package's own limit has this frame. The same words that a test
      # prints about another program do not.
      elif .limit[$package] and ($output | startswith("testing.(*M).startAlarm")) then
        .cut[$package] = .limit[$package]
      # The go command kills a binary that outlives its limit by a minute, and
      # says so under the test that ran, if any. Keep what the alarm wrote.
      elif $output | startswith("*** Test killed with quit: ran too long") then
        .cut[$package] = (.cut[$package] // "")
        | .running[$package] = (.running[$package] // [$event.Test // empty])
      # A test that reported an error and was still running has no "fail" event.
      elif $event.Test != null and $event.OutputType == "error" then .failed += [$event.Test]
      else . end
    elif $event.Action == "build-fail" then .failed += [$event.ImportPath]
    elif $event.Action == "fail" and $event.Test != null then .failed += [$event.Test]
    elif $event.Action == "fail" then .ended[$package] = $event.Elapsed
    elif $event.Action == "pass" and $event.Test != null and ($event.Test | contains("/") | not) then .passed += 1
    else . end
)
# A package that passed was not cut off, whatever its tests printed.
| .ended as $ended | .cut |= with_entries(select(.key | in($ended)))
| . as $run
| (.failed + ((.ended | keys) - (.cut | keys)) | unique) as $failed
| ([.cut[] | select(. != "")] | unique | join(", ")) as $limits
| ((if $limits == "" then "test time" else $limits end) + " limit"
    + (if $setting == "" then "" else " (\($setting))" end)) as $limit
| if .cut == {} then empty
  else
    (if $failed == [] then "cut off by the \($limit): no test failed, but this is not a pass"
      else "failed: \($failed | listed). The \($limit) also cut off:" end),
    (.cut | keys[] | . as $package
      | "  package \($package) after \($run.ended[$package] // "?") s, running: "
        + ($run.running[$package] // [] | if . == [] then "no test (setup or teardown)" else listed end)),
    "  \(count(.passed; "test")) had passed; the 1-minute load is \($load)",
    (if $failed == [] and $setting != "" then
      "  run it again when the machine is less busy, or choose a longer limit openly, for example \($setting)=25m"
    else empty end)
  end
| "observable go test: " + .
