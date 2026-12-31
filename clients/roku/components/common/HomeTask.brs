sub init()
    m.top.functionName = "runHome"
end sub

sub runHome()
    if m.top.job = "learn"
        out = Home_Learn(m.top.told)
        m.top.told = out.told
        m.top.usable = out.usable
    else
        m.top.slot = Home_Choose(m.top.inUse)
    end if
    m.top.control = "DONE"
end sub
