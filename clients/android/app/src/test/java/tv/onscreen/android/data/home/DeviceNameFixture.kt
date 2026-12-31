package tv.onscreen.android.data.home

import io.mockk.every
import io.mockk.mockk
import tv.onscreen.android.data.device.ClientName

fun deviceName(): ClientName = mockk { every { value } returns "Test TV" }
