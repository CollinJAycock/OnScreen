using System;
using System.Collections.Generic;
using System.Linq;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using Microsoft.Web.WebView2.Core;
using Windows.ApplicationModel;
using Windows.Data.Json;
using Windows.Graphics.Display;
using Windows.Graphics.Display.Core;
using Windows.Security.ExchangeActiveSyncProvisioning;
using Windows.Storage;
using Windows.System.Profile;
using Windows.UI.Core;
using Windows.UI.Popups;
using Windows.UI.Xaml;
using Windows.UI.Xaml.Controls;
using Windows.UI.Xaml.Input;
using Windows.UI.Xaml.Navigation;
using Windows.Web.Http;

namespace OnScreen.Xbox
{
    /// <summary>
    /// The whole shell: ask for the OnScreen server, then show its TV app
    /// (<server>/tvapp/) in a WebView2, or that of the box at home that
    /// belongs to it (Home.cs). The page tells the shell when to exit
    /// and when to change server; the shell tells the page the console model
    /// and what the TV takes (query string, see ../src/lib/shell.ts), and
    /// passes on the system's Back request.
    /// </summary>
    public sealed partial class MainPage : Page
    {
        private const string ServerKey = "server";
        private const string TvAppPath = "/tvapp/";
        // The server's page when it was built without the TV app
        // (internal/tvui/placeholder).
        private const string PlaceholderMarker = "TV app isn't included";
        // A page of the box that says nothing in this time isn't one that can
        // be used.
        private static readonly TimeSpan HelloWait = TimeSpan.FromSeconds(15);
        // The same for a page that is loaded: it says hello as its first thing,
        // and a router's page never does.
        private static readonly TimeSpan LoadedWait = TimeSpan.FromSeconds(5);
        // When the main server is asked about the box while the box's page is
        // shown: after its first screen, and from then on now and again.
        private static readonly TimeSpan FirstLook = TimeSpan.FromSeconds(3);
        private static readonly TimeSpan NextLook = TimeSpan.FromHours(6);

        private readonly ApplicationDataContainer settings = ApplicationData.Current.LocalSettings;
        private bool webReady;
        // Until the page reports that the controller reaches it as key
        // events ("nativeKeys"), the system's Back request is the only way B
        // gets to it, so it is forwarded as a "back" message.
        private bool forwardBack = true;
        private CancellationTokenSource pendingBack;
        // The console hands the web view no controller key events (the
        // page's key log showed only its own Gamepad API polling, code 0),
        // so the shell passes the window's gamepad keys on as "key"
        // messages. Off for good once the page reports key events of its own
        // ("webKeys"), or both would arrive.
        private bool forwardKeys = true;
        // The console's own player for what the web view can't play (NativePlayer).
        private NativePlayer native;
        // The server the web view shows (scheme, host and port). The web view
        // navigates nowhere else (about:blank aside), only its pages' messages
        // drive the shell, and the native player loads only its streams: a
        // page from anywhere else (a redirect to a sign-in or captive portal,
        // a typo'd host) would otherwise own the bridge (load, exit, change
        // server, the key forwarding).
        private Uri serverOrigin;
        // The one before.
        private Uri lastOrigin;
        // Which of the two servers that is: the one that was entered, or the
        // box at home.
        private readonly Home home;
        // Counts the TV app's pages, and which of them said hello (Home.cs).
        private int page;
        private int helloFrom;
        // The web view's own number for the last one.
        private ulong navigation;
        // The main server's page is asked for the second time.
        private bool again;

        public MainPage()
        {
            InitializeComponent();
            home = new Home(new HomeStore(settings), DeviceModel(), async server => server != null && await CheckServerAsync(server) == null);
        }

        protected override async void OnNavigatedTo(NavigationEventArgs e)
        {
            base.OnNavigatedTo(e);
            SystemNavigationManager.GetForCurrentView().BackRequested += OnBackRequested;
            CoreWindow window = Window.Current.CoreWindow;
            window.KeyDown += (s, a) => ForwardKey(a, "keydown");
            window.KeyUp += (s, a) => ForwardKey(a, "keyup");
            // Not in the middle of renewing a sign-in: with the answer lost,
            // the token that is left is of no use any more.
            Application.Current.Suspending += async (s, a) =>
            {
                SuspendingDeferral wait = a.SuspendingOperation.GetDeferral();
                try
                {
                    await home.CloseAsync();
                }
                finally
                {
                    wait.Complete();
                }
            };
            Application.Current.Resuming += (s, a) => home.Resume();
            native = new NativePlayer(Native, PostToPage, IsServerUri);
            _ = WriteDisplayReportAsync();
            if (settings.Values[ServerKey] is string saved && saved.Length > 0)
            {
                ServerBox.Text = saved;
                await StartAsync();
            }
            else
            {
                ShowPrompt(null);
            }
        }

        // ── Server prompt ───────────────────────────────────────────────────

        private void ShowPrompt(string error)
        {
            Web.Visibility = Visibility.Collapsed;
            Prompt.Visibility = Visibility.Visible;
            Status.Text = error ?? "";
            ConnectButton.IsEnabled = true;
            ServerBox.Focus(FocusState.Programmatic);
        }

        private async void Connect_Click(object sender, RoutedEventArgs e) => await ConnectAsync();

        private async void ServerBox_KeyDown(object sender, KeyRoutedEventArgs e)
        {
            if (e.Key == Windows.System.VirtualKey.Enter)
            {
                e.Handled = true;
                await ConnectAsync();
            }
        }

        private async Task ConnectAsync()
        {
            string typed = ServerBox.Text.Trim().TrimEnd('/');
            if (typed.Length == 0)
            {
                Status.Text = "Enter your server's address.";
                return;
            }
            ConnectButton.IsEnabled = false;
            Status.Text = "Checking the server…";
            // The same server again, after it gave no answer: the box at home
            // may be there meanwhile.
            string saved = settings.Values[ServerKey] as string;
            if (saved != null && Candidates(typed).Contains(saved))
            {
                await home.DecideAsync();
                // Or the web view gets through where the check below doesn't.
                if (home.Active == Slot.Box || home.Unsure)
                {
                    await OpenAsync(home.Server);
                    return;
                }
            }
            string lastError = "The server didn't answer.";
            foreach (string candidate in Candidates(typed))
            {
                string error = await CheckServerAsync(candidate);
                if (error == null)
                {
                    // The box goes with its main server.
                    if (saved != null && saved != candidate) home.ForgetServer();
                    settings.Values[ServerKey] = candidate;
                    await StartAsync();
                    return;
                }
                lastError = error;
            }
            ConnectButton.IsEnabled = true;
            Status.Text = lastError;
        }

        /// <summary>The addresses to try: as typed when it has a scheme,
        /// else https first, then http (a LAN server is usually plain http).</summary>
        private static IEnumerable<string> Candidates(string typed)
        {
            if (typed.StartsWith("http://", StringComparison.OrdinalIgnoreCase) ||
                typed.StartsWith("https://", StringComparison.OrdinalIgnoreCase))
            {
                yield return typed;
                yield break;
            }
            yield return "https://" + typed;
            yield return "http://" + typed;
        }

        /// <summary>null when <paramref name="server"/> serves the TV app;
        /// otherwise what to tell the user.</summary>
        private static async Task<string> CheckServerAsync(string server)
        {
            if (!Uri.TryCreate(server + TvAppPath, UriKind.Absolute, out Uri uri))
            {
                return "That isn't a server address.";
            }
            try
            {
                using (var client = new HttpClient())
                using (var cts = new CancellationTokenSource(TimeSpan.FromSeconds(8)))
                {
                    HttpResponseMessage resp = await client.GetAsync(uri).AsTask(cts.Token);
                    if (!resp.IsSuccessStatusCode)
                    {
                        return $"{server} answered {(int)resp.StatusCode}: is it an OnScreen server?";
                    }
                    string body = await resp.Content.ReadAsStringAsync();
                    if (body.Contains(PlaceholderMarker))
                    {
                        return "This OnScreen server doesn't include the TV app yet. Update the server, then try again.";
                    }
                    return null;
                }
            }
            catch (TaskCanceledException)
            {
                return $"{server} didn't answer in time.";
            }
            catch (Exception ex)
            {
                return $"Couldn't reach {server}: {ex.Message}";
            }
        }

        // ── The TV app ──────────────────────────────────────────────────────

        /// <summary>The TV app of the box at home, if one is known and answers
        /// within a second and a half; otherwise the main server's.</summary>
        private async Task StartAsync()
        {
            await home.DecideAsync();
            await OpenAsync(home.Server);
        }

        /// <param name="secondTime">Its page didn't come up a moment ago.</param>
        private async Task OpenAsync(string server, bool secondTime = false)
        {
            again = secondTime;
            if (!Uri.TryCreate(server, UriKind.Absolute, out Uri origin) || !IsHttp(origin))
            {
                ShowPrompt("That isn't a server address.");
                return;
            }
            lastOrigin = serverOrigin;
            serverOrigin = origin;
            Prompt.Visibility = Visibility.Collapsed;
            Web.Visibility = Visibility.Visible;
            try
            {
                if (!webReady)
                {
                    // Transparent where the page is: the native player draws
                    // behind it, and the page clears its own background while
                    // that plays.
                    Environment.SetEnvironmentVariable("WEBVIEW2_DEFAULT_BACKGROUND_COLOR", "00000000");
                    await Web.EnsureCoreWebView2Async();
                    CoreWebView2Settings s = Web.CoreWebView2.Settings;
                    s.AreDefaultContextMenusEnabled = false;
                    s.IsZoomControlEnabled = false;
                    s.IsStatusBarEnabled = false;
                    s.AreBrowserAcceleratorKeysEnabled = false;
#if !DEBUG && !DEVTOOLS
                    s.AreDevToolsEnabled = false;
#endif
                    Web.CoreWebView2.WebMessageReceived += OnWebMessage;
                    Web.CoreWebView2.NavigationCompleted += OnNavigationCompleted;
                    Web.CoreWebView2.NavigationStarting += OnNavigationStarting;
                    // No pop-ups (the TV app opens none): a window.open or a
                    // target=_blank link would put another origin in a window
                    // of its own.
                    Web.CoreWebView2.NewWindowRequested += (_, a) => a.Handled = true;
                    webReady = true;
                }
                forwardBack = true;
                page++;
                Web.CoreWebView2.Navigate(TvAppUrl(server) + home.PageParams());
                Web.Focus(FocusState.Programmatic);
                if (home.Active == Slot.Box) _ = LeaveSilentBoxAsync(page);
                else if (home.Unsure || again) _ = LeaveSilentMainAsync(page, HelloWait);
            }
            catch (Exception ex)
            {
                ShowPrompt($"Couldn't start the web view: {ex.Message}");
            }
        }

        private static bool IsHttp(Uri uri) =>
            uri.Scheme == Uri.UriSchemeHttp || uri.Scheme == Uri.UriSchemeHttps;

        /// <summary>Whether <paramref name="uri"/> is an http(s) address on
        /// the server (scheme, host and port).</summary>
        private bool IsServerUri(Uri uri) => IsAt(uri, serverOrigin);

        private static bool IsAt(Uri uri, Uri origin) =>
            uri != null && origin != null && uri.IsAbsoluteUri && IsHttp(uri) &&
            Uri.Compare(uri, origin, UriComponents.SchemeAndServer, UriFormat.SafeUnescaped,
                StringComparison.OrdinalIgnoreCase) == 0;

        private bool IsServerUri(string uri) => Uri.TryCreate(uri, UriKind.Absolute, out Uri u) && IsServerUri(u);

        /// <summary>A redirect from the http server to https on the same host
        /// (the TV apps' rule: an upgrade, never a downgrade or another
        /// host): the https origin becomes the server, and is saved.</summary>
        private bool AdoptTlsUpgrade(CoreWebView2NavigationStartingEventArgs args)
        {
            if (!args.IsRedirected || serverOrigin == null || serverOrigin.Scheme != Uri.UriSchemeHttp) return false;
            // Only the server that was entered: the box is where it proved to be.
            if (home.Active == Slot.Box) return false;
            if (!Uri.TryCreate(args.Uri, UriKind.Absolute, out Uri to) || to.Scheme != Uri.UriSchemeHttps) return false;
            if (!string.Equals(to.Host, serverOrigin.Host, StringComparison.OrdinalIgnoreCase)) return false;
            string upgraded = to.GetLeftPart(UriPartial.Authority);
            serverOrigin = new Uri(upgraded);
            settings.Values[ServerKey] = upgraded;
            return true;
        }

        private async void OnNavigationStarting(CoreWebView2 sender, CoreWebView2NavigationStartingEventArgs args)
        {
            navigation = args.NavigationId;
            // Only the server's pages, and the blank page Change server leaves.
            if (args.Uri != "about:blank" && !IsServerUri(args.Uri) && !AdoptTlsUpgrade(args))
            {
                args.Cancel = true;
                return;
            }
            // A new document says for itself how the controller reaches it
            // ("nativeKeys", "webKeys"): until it does, forward both, as at
            // the first load. The last page's answer doesn't hold for the
            // next (another server's build may never send "webKeys", and its
            // controller would have stayed dead).
            forwardKeys = true;
            forwardBack = true;
            pendingBack?.Cancel();
            // A reload or another server: nothing left drives the native player.
            await native.StopAsync();
        }

        private async void OnNavigationCompleted(CoreWebView2 sender, CoreWebView2NavigationCompletedEventArgs args)
        {
            if (Prompt.Visibility == Visibility.Visible) return;
            // The box's page, say, given up for the main server's before it was there.
            if (args.NavigationId != navigation) return;
            if (args.IsSuccess)
            {
                // A router's page, maybe, while the internet is down.
                if (home.Active == Slot.Main && (home.Unsure || again)) await LeaveSilentMainAsync(page, LoadedWait);
            }
            else if (home.Active == Slot.Box) await ActAsync(await home.UnusableAsync(), page);
            else await MainIsSilentAsync(page, $"Couldn't load the TV app ({args.WebErrorStatus}). Check the server, or enter another.");
        }

        private async Task LeaveSilentMainAsync(int from, TimeSpan wait)
        {
            await Task.Delay(wait);
            if (from == page && helloFrom != from) await MainIsSilentAsync(from, "The server didn't answer. Check it, or enter another.");
        }

        /// <summary>The main server's page didn't come up. It is asked once more;
        /// then the box, if there is one: without internet that is there.</summary>
        private async Task MainIsSilentAsync(int from, string why)
        {
            if (from != page || Prompt.Visibility == Visibility.Visible) return;
            if (home.Known && !again)
            {
                await OpenAsync(home.Server, true);
                return;
            }
            page++; // only once, whoever noticed it
            from = page;
            if (home.Known) await home.DecideAsync(true);
            if (from != page) return;
            if (home.Active == Slot.Box) await OpenAsync(home.Server);
            else ShowPrompt(why);
        }

        /// <summary><server>/tvapp/index.html with what only native code
        /// knows: the console model and what the TV takes.</summary>
        private static string TvAppUrl(string server)
        {
            var q = new List<string> { "shell=xbox", "device=" + Uri.EscapeDataString(DeviceModel()), "native=1" };
            DisplayCaps(out bool? uhd, out bool? hdr);
            if (uhd.HasValue) q.Add("uhd=" + (uhd.Value ? "1" : "0"));
            if (hdr.HasValue) q.Add("hdr=" + (hdr.Value ? "1" : "0"));
            return server + TvAppPath + "index.html?" + string.Join("&", q);
        }

        /// <summary>"Xbox Series X", "Xbox One S"…; "Windows" on a PC.</summary>
        private static string DeviceModel()
        {
            try
            {
                if (AnalyticsInfo.VersionInfo.DeviceFamily != "Windows.Xbox") return "Windows";
                string name = new EasClientDeviceInformation().SystemProductName;
                return string.IsNullOrWhiteSpace(name) ? "Xbox" : name.Trim();
            }
            catch
            {
                return "Xbox";
            }
        }

        /// <summary>From the HDMI output (Xbox only; null on a PC): whether
        /// the TV takes 2160p, and HDR10 (SMPTE ST 2084) in any mode.</summary>
        private static void DisplayCaps(out bool? uhd, out bool? hdr)
        {
            uhd = null;
            hdr = null;
            try
            {
                HdmiDisplayInformation hdmi = HdmiDisplayInformation.GetForCurrentView();
                if (hdmi == null) return;
                IReadOnlyList<HdmiDisplayMode> modes = hdmi.GetSupportedDisplayModes();
                uhd = modes.Any(m => m.ResolutionHeightInRawPixels >= 2160);
                hdr = modes.Any(m => m.IsSmpte2084Supported);
            }
            catch
            {
                // No HDMI information: the page falls back to the browser's.
            }
        }

        /// <summary>Everything the display APIs say (HDMI modes and their HDR
        /// flags, advanced colour) to LocalState\display.txt, readable over
        /// Device Portal: which API answers a TV's HDR10 truthfully differs
        /// by console and setting.</summary>
        private static async Task WriteDisplayReportAsync()
        {
            var sb = new StringBuilder();
            sb.AppendLine("written " + DateTimeOffset.Now.ToString("o"));
            try
            {
                HdmiDisplayInformation hdmi = HdmiDisplayInformation.GetForCurrentView();
                if (hdmi == null)
                {
                    sb.AppendLine("hdmi: none");
                }
                else
                {
                    sb.AppendLine("current: " + DescribeMode(hdmi.GetCurrentDisplayMode()));
                    IReadOnlyList<HdmiDisplayMode> modes = hdmi.GetSupportedDisplayModes();
                    sb.AppendLine("modes: " + modes.Count + ", with SMPTE 2084: " + modes.Count(m => m.IsSmpte2084Supported) + ", Dolby Vision low latency: " + modes.Count(m => m.IsDolbyVisionLowLatencySupported));
                    foreach (HdmiDisplayMode m in modes) sb.AppendLine("  " + DescribeMode(m));
                }
            }
            catch (Exception ex)
            {
                sb.AppendLine("hdmi error: " + ex.Message);
            }
            try
            {
                AdvancedColorInfo aci = DisplayInformation.GetForCurrentView().GetAdvancedColorInfo();
                sb.AppendLine("advanced colour: kind " + aci.CurrentAdvancedColorKind +
                    ", HDR10 metadata " + aci.IsHdrMetadataFormatCurrentlySupported(HdrMetadataFormat.Hdr10) +
                    ", max " + aci.MaxLuminanceInNits + " nits, SDR white " + aci.SdrWhiteLevelInNits + " nits");
            }
            catch (Exception ex)
            {
                sb.AppendLine("advanced colour error: " + ex.Message);
            }
            try
            {
                StorageFile f = await ApplicationData.Current.LocalFolder.CreateFileAsync("display.txt", CreationCollisionOption.ReplaceExisting);
                await FileIO.WriteTextAsync(f, sb.ToString());
            }
            catch
            {
                // Diagnostics only.
            }
        }

        private static string DescribeMode(HdmiDisplayMode m) =>
            m == null ? "none" :
            m.ResolutionWidthInRawPixels + "x" + m.ResolutionHeightInRawPixels + "@" + m.RefreshRate.ToString("0.###") +
            " " + m.ColorSpace + " " + m.PixelEncoding + " " + m.BitsPerPixel + "bpp" +
            (m.IsSmpte2084Supported ? " 2084" : "") + (m.Is2086MetadataSupported ? " 2086" : "") +
            (m.IsSdrLuminanceSupported ? " sdr" : "") + (m.IsDolbyVisionLowLatencySupported ? " dv-ll" : "") + (m.StereoEnabled ? " stereo" : "");

        // ── The box at home (Home.cs) ───────────────────────────────────────

        private async Task OnHomeMessageAsync(JsonObject message)
        {
            int from = page;
            string op = Json.Text(message, "op");
            if (op == "hello" && helloFrom != from) // and not a reload of it
            {
                helloFrom = from;
                if (home.Active == Slot.Main) home.MainIsHeard();
                if (home.Active == Slot.Box) _ = LookNowAndAgainAsync(from);
            }
            List<Act> acts = await home.HandleAsync(message);
            await ActAsync(acts, from);
            // "changeServer" comes next otherwise, and says it.
            if (op == "signedOut" && !Json.IsTrue(message, "leaving")) await SayNotRemovedAsync();
            if (Json.IsTrue(message, "look") && acts.Count == 0 && home.Active == Slot.Box) await ActAsync(await home.LookFromBoxAsync(), from);
        }

        /// <summary>Signed out, and a sign-in is still stored on the console.</summary>
        private async Task SayNotRemovedAsync()
        {
            if (!home.NotRemoved) return;
            try
            {
                await new MessageDialog(
                    "Your sign-in couldn't be deleted from this console. To remove it, delete the app's saved data in the console's settings.",
                    "Signed out, but not removed").ShowAsync();
            }
            catch (Exception)
            {
                // It is on the screen already.
            }
        }

        /// <summary>For the page that was shown then: another one isn't meant.</summary>
        private async Task ActAsync(List<Act> acts, int from)
        {
            foreach (Act act in acts)
            {
                if (from != page || Web.Visibility != Visibility.Visible) return;
                if (act.Go) await OpenAsync(home.Server);
                else PostToPage(act.Say);
            }
        }

        private async Task LookNowAndAgainAsync(int from)
        {
            TimeSpan wait = FirstLook;
            while (true)
            {
                await Task.Delay(wait);
                if (from != page || home.Active != Slot.Box) return;
                await ActAsync(await home.LookFromBoxAsync(), from);
                wait = NextLook;
            }
        }

        /// <summary>Back to the main server when the box's page says nothing.</summary>
        private async Task LeaveSilentBoxAsync(int from)
        {
            await Task.Delay(HelloWait);
            if (from == page && helloFrom != from && home.Active == Slot.Box) await ActAsync(await home.UnusableAsync(), from);
        }

        /// <summary>Home's part of the app's settings.</summary>
        private sealed class HomeStore : IHomeStore
        {
            private readonly ApplicationDataContainer settings;
            private readonly ApplicationDataContainer kept;

            public HomeStore(ApplicationDataContainer settings)
            {
                this.settings = settings;
                kept = settings.CreateContainer("home", ApplicationDataCreateDisposition.Always);
            }

            public string MainServer => settings.Values[ServerKey] as string;

            public string Note(string name) => kept.Values[name] as string;

            public void SetNote(string name, string value) => Set(name, value);

            /// <summary>A value that can't be kept (a full disk) isn't there:
            /// what it replaces has no meaning any more.</summary>
            private void Set(string name, object value)
            {
                try
                {
                    if (value == null) kept.Values.Remove(name);
                    else kept.Values[name] = value;
                }
                catch (Exception)
                {
                    try
                    {
                        kept.Values.Remove(name);
                    }
                    catch (Exception)
                    {
                        // Nothing more to be done about it.
                    }
                }
            }

            public SignIn Read(Slot slot)
            {
                if (!(kept.Values[Name(slot)] is ApplicationDataCompositeValue v) || !(v["access"] is string access)) return null;
                return new SignIn
                {
                    Access = access,
                    Refresh = v["refresh"] as string ?? "",
                    Asset = v["asset"] as string ?? "",
                    UserId = v["user"] as string ?? "",
                    Username = v["name"] as string ?? "",
                    IsAdmin = v["admin"] as bool? ?? false,
                    At = v["at"] as long? ?? 0,
                };
            }

            public void Keep(Slot slot, SignIn s)
            {
                // One value of its own each: a setting takes 8 KB, and a
                // composite 64.
                Set(Name(slot), s == null ? null : new ApplicationDataCompositeValue
                {
                    ["access"] = s.Access,
                    ["refresh"] = s.Refresh,
                    ["asset"] = s.Asset,
                    ["user"] = s.UserId,
                    ["name"] = s.Username,
                    ["admin"] = s.IsAdmin,
                    ["at"] = s.At,
                });
            }

            private static string Name(Slot slot) => slot == Slot.Main ? "main_sign_in" : "box_sign_in";
        }

        /// <summary>A message for the page (UI thread).</summary>
        private void PostToPage(JsonObject o)
        {
            if (webReady && Web.CoreWebView2 != null) Web.CoreWebView2.PostWebMessageAsJson(o.Stringify());
        }

        private async void OnWebMessage(CoreWebView2 sender, CoreWebView2WebMessageReceivedEventArgs args)
        {
            // Only the server's own page drives the shell. The one that was
            // replaced just now may still say that the user signed out.
            bool late = !IsServerUri(args.Source);
            if (late && !(Uri.TryCreate(args.Source, UriKind.Absolute, out Uri source) && IsAt(source, lastOrigin))) return;
            JsonObject message;
            string type;
            try
            {
                message = JsonObject.Parse(args.WebMessageAsJson);
                type = message.GetNamedString("type", "");
            }
            catch
            {
                return;
            }
            if (late)
            {
                if (type != "home" || Json.Text(message, "op") != "signedOut" || Json.IsTrue(message, "rejected")) return;
                home.SignedOutLate();
                await SayNotRemovedAsync();
                return;
            }
            switch (type)
            {
                case "native":
                    await native.HandleAsync(message);
                    // The page keeps the keyboard focus whatever the player did
                    // (B is the page's, through the web view).
                    if (Web.Visibility == Visibility.Visible) Web.Focus(FocusState.Programmatic);
                    break;
                case "exit":
                    Application.Current.Exit();
                    break;
                case "home":
                    await OnHomeMessageAsync(message);
                    break;
                case "changeServer":
                    page++; // whatever the page still says isn't acted on
                    await native.StopAsync();
                    home.ForgetServer();
                    settings.Values.Remove(ServerKey);
                    Web.CoreWebView2.Navigate("about:blank");
                    await Task.Yield();
                    ShowPrompt(null);
                    await SayNotRemovedAsync();
                    break;
                case "nativeKeys":
                    forwardBack = false;
                    pendingBack?.Cancel();
                    break;
                case "webKeys":
                    forwardKeys = false;
                    break;
            }
        }

        // ── Controller keys ─────────────────────────────────────────────────

        /// <summary>A gamepad key (VK_GAMEPAD_*, 195-218) to the page, which
        /// plays it as the key event a web view would have had
        /// (../src/lib/shell.ts). If B comes this way too, the system's Back
        /// request it also raises is no longer forwarded; a Series X raises
        /// only the Back request for B, so that stays the way B arrives.</summary>
        private void ForwardKey(KeyEventArgs e, string type)
        {
            int code = (int)e.VirtualKey;
            if (code < 195 || code > 218) return;
            if (!forwardKeys || Web.Visibility != Visibility.Visible || !webReady) return;
            if (code == (int)Windows.System.VirtualKey.GamepadB && DateTimeOffset.Now < native.IgnoreBackUntil)
            {
                // The TV is resyncing after a display-mode change (NativePlayer).
                e.Handled = true;
                return;
            }
            if (code == (int)Windows.System.VirtualKey.GamepadB)
            {
                forwardBack = false;
                pendingBack?.Cancel();
            }
            bool repeat = type == "keydown" && e.KeyStatus.WasKeyDown;
            Web.CoreWebView2.PostWebMessageAsJson(
                "{\"type\":\"key\",\"event\":\"" + type + "\",\"code\":" + code +
                ",\"repeat\":" + (repeat ? "true" : "false") + "}");
            e.Handled = true;
        }

        // ── Back ────────────────────────────────────────────────────────────

        private async void OnBackRequested(object sender, BackRequestedEventArgs e)
        {
            if (Web.Visibility != Visibility.Visible || !webReady) return; // the prompt: the system's Back
            // The app is the page's to leave (its exit popup), never the
            // system's on B.
            e.Handled = true;
            if (!forwardBack || DateTimeOffset.Now < native.IgnoreBackUntil) return;
            // B may also reach the page as a key event; give the page a moment
            // to say so ("nativeKeys" cancels this) before playing it as Back.
            pendingBack?.Cancel();
            var cts = new CancellationTokenSource();
            pendingBack = cts;
            try
            {
                await Task.Delay(150, cts.Token);
            }
            catch (TaskCanceledException)
            {
                return;
            }
            if (forwardBack) Web.CoreWebView2.PostWebMessageAsJson("{\"type\":\"back\"}");
        }
    }
}
