# flate output samples

Input for the parser and CLI tests. All names and values are made up.

The JSON shape and the failure texts (`stderr-*failure*.txt`,
`build-stderr-broken.txt`, `build-stderr-blocked.txt`) match flate v0.8.0, except
that flate also writes the fields `oldChart` and `newChart`, which flux-diff does
not use.

flate v0.8.0 no longer prints the `SOPSUnreadable` lines in `stderr-warnings.txt`
and `stderr-grouped-warnings.txt`; they are from v0.7.3. They stay as input
because they are the only warnings with a line of keys below them, and because
flux-diff must not name an object twice if flate reports it again.
