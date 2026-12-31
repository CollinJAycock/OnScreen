// Live TV has a player of its own (routes/livetv). While a channel plays the app stays with its
// server, as it does under a film: the root layout asks here.
export const onAir = $state({ live: false });
