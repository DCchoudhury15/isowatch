# Security policy

IsoWatch sees the SQL of your app, and the proxy sits between your app and
its database. Please report security problems in it privately.

## How to report

Report it privately on GitHub:
https://github.com/DCchoudhury15/isowatch/security/advisories/new

Please include:

- what you did, what you expected, and what happened
- the version, and how you run it (library, proxy or collector)
- a small example, with made up data only

You will get a reply within 5 days. Fixes for confirmed problems are released
as soon as they are ready, and you will be credited unless you ask not to be.

## What counts

For example:

- a value from your data in a span, a log line, a metric or a Slack message,
  although IsoWatch should have left it out. By default it hashes row keys and
  removes the values from the SQL
- a way to get past the login or the TLS settings of the proxy
- a way to make IsoWatch run SQL that the app did not send, or change what
  the app gets back
- input that stops the proxy or the collector

A bug that IsoWatch missed, or an alert that is wrong, is a normal issue:
https://github.com/DCchoudhury15/isowatch/issues

## Which versions get fixes

The newest release. A check looks for known problems in Go and in all
packages every week.
