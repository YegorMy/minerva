// Package framing holds the fixed request-framing texts shared by the laboratory commands.
package framing

// LME is the lme-framing/1 text: how LongMemEval timestamps and turn order must be read.
// Changing a byte changes the LME manifest framing hash.
const LME = `lme-framing/1
Timestamps are floating wall-clock times of the form YYYY-MM-DDTHH:MM:00Z. The trailing Z is only a carrier: the real timezone is unknown and the value must not be read as UTC.
A timestamp belongs to a whole conversation session and has minute precision. Turns have no time of their own; every turn of a session carries the session timestamp.
The order of turns inside a session is the order of the events (turn ordinal). Sessions are ordered by timestamp, ties by their original order.
A relative date inside a session ("yesterday", "last week") is relative to that session's timestamp.
The question date, when given, is the current time of the question in the same floating wall-clock form.
`
