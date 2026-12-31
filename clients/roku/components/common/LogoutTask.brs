sub init()
    m.top.functionName = "runLogout"
end sub

sub runLogout()
    Home_SignOut()
    m.top.control = "DONE"
end sub
