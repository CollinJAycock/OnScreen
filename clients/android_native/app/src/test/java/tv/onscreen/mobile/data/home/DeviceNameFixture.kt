package tv.onscreen.mobile.data.home

import io.mockk.every
import io.mockk.mockk
import tv.onscreen.mobile.data.device.DeviceName

fun deviceName(): DeviceName = mockk { every { value } returns "Test TV" }
