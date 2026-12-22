' How often a paused player re-reads the item for a position another device
' reported (PlayerScene's syncTimer, which ticks every 5 s). Pure
' (tests/PausedSync_test.brs).

' The wait between reads after pausedMs of pause: every tick for the
' first 2 minutes (the "continue on the phone, come back" case), every
' 30 s to half an hour, then every 5 minutes. At a flat 5 s a Roku left
' paused overnight sent ~35,000 full item reads (and kept its token fresh).
function PausedSync_IntervalMs(pausedMs as Integer) as Integer
    if pausedMs < 120000 then return 5000
    if pausedMs < 1800000 then return 30000
    return 300000
end function

' Whether a tick sinceLastMs after the last read should read again. A
' second of slack, as the timer's 5 s ticks don't land exactly 5000 ms
' apart. sinceLastMs < 0 means no read yet in this pause.
function PausedSync_Due(pausedMs as Integer, sinceLastMs as Integer) as Boolean
    if sinceLastMs < 0 then return true
    return sinceLastMs >= PausedSync_IntervalMs(pausedMs) - 1000
end function

' Where a paused player should seek after a read, or -1 to stay put.
' remoteMs is the item's view_offset_ms, localMs this player's playhead,
' lastReportedMs the position this player last sent (-1 = none yet).
'
' A remote 0 is never a target: it means "no resume point", which is what
' the server reports for a film or episode paused before its started floor
' (2 minutes, or 5% under 40 minutes; migration 00067) and for anything
' marked unwatched. Seeking there rewound a pause in the first two minutes
' to the start, and on a direct play reopened the stream from byte 0, a
' few seconds after every pause. Within 2 s of our own report is our echo,
' and within 2 s of the playhead is no change.
function PausedSync_SeekTarget(remoteMs as Dynamic, localMs as Integer, lastReportedMs as Integer) as Integer
    if remoteMs = invalid then return -1
    remote = Int(remoteMs)
    if remote <= 0 then return -1
    if lastReportedMs >= 0 and Abs(remote - lastReportedMs) < 2000 then return -1
    if Abs(remote - localMs) < 2000 then return -1
    return remote
end function
