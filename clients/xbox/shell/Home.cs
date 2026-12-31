using System;
using System.Collections.Generic;
using System.Linq;
using System.Net;
using System.Net.Http;
using System.Net.Http.Headers;
using System.Net.Sockets;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using Windows.Data.Json;

namespace OnScreen.Xbox
{
    /// <summary>Which of the two servers.</summary>
    internal enum Slot
    {
        /// <summary>The main server, whose address was entered.</summary>
        Main,
        /// <summary>The box at home that belongs to it.</summary>
        Box,
    }

    /// <summary>A sign-in on one server.</summary>
    internal sealed class SignIn
    {
        public string Access = "";
        public string Refresh = "";
        public string Asset = "";
        public string UserId = "";
        public string Username = "";
        public bool IsAdmin;
        /// <summary>When it was made or renewed, by this console's clock (ms).</summary>
        public long At;

        /// <summary>From the server's token pair; null when that is none.</summary>
        public static SignIn FromPair(IJsonValue value, long at)
        {
            JsonObject pair = Json.Object(value);
            if (pair == null || Json.Text(pair, "access_token").Length == 0) return null;
            return new SignIn
            {
                Access = Json.Text(pair, "access_token"),
                Refresh = Json.Text(pair, "refresh_token"),
                Asset = Json.Text(pair, "asset_token"),
                UserId = Json.Text(pair, "user_id"),
                Username = Json.Text(pair, "username"),
                IsAdmin = Json.IsTrue(pair, "is_admin"),
                At = at,
            };
        }

        /// <summary>The other way round, for the page.</summary>
        public JsonObject ToPair()
        {
            var o = new JsonObject();
            Json.Set(o, "access_token", Access);
            Json.Set(o, "refresh_token", Refresh);
            Json.Set(o, "asset_token", Asset);
            Json.Set(o, "user_id", UserId);
            Json.Set(o, "username", Username);
            Json.Set(o, "is_admin", IsAdmin);
            return o;
        }
    }

    /// <summary>The box as it was last heard of.</summary>
    internal sealed class HomeBox
    {
        public string Id = "";
        public string Name = "";
        public string Key = "";
        public List<string> Addresses = new List<string>();
        /// <summary>Whose key it is: the box proves itself to this person.</summary>
        public string Person = "";
        /// <summary>In the same home as this console; null when that can't be told.</summary>
        public bool? Near;

        public static HomeBox Parse(IJsonValue value)
        {
            JsonObject o = Json.Object(value);
            if (o == null || Json.Text(o, "key").Length == 0 || Json.Text(o, "id").Length == 0) return null;
            var b = new HomeBox { Id = Json.Text(o, "id"), Name = Json.Text(o, "name"), Key = Json.Text(o, "key"), Person = Json.Text(o, "person") };
            foreach (IJsonValue a in Json.Array(o, "addresses"))
            {
                if (a.ValueType == JsonValueType.String) b.Addresses.Add(a.GetString());
            }
            if (o.TryGetValue("near", out IJsonValue near) && near.ValueType == JsonValueType.Boolean) b.Near = near.GetBoolean();
            return b;
        }

        public string Stringify()
        {
            var o = new JsonObject();
            Json.Set(o, "id", Id);
            Json.Set(o, "name", Name);
            Json.Set(o, "key", Key);
            Json.Set(o, "person", Person);
            var all = new JsonArray();
            foreach (string a in Addresses) all.Add(JsonValue.CreateStringValue(a));
            o["addresses"] = all;
            return o.Stringify();
        }
    }

    /// <summary>Where things are kept. Nothing here throws: what can't be kept
    /// isn't there the next time.</summary>
    internal interface IHomeStore
    {
        /// <summary>The main server's address, as it was entered.</summary>
        string MainServer { get; }
        SignIn Read(Slot slot);
        /// <summary>Keep a sign-in, or delete the one that is kept (null).</summary>
        void Keep(Slot slot, SignIn signIn);
        string Note(string name);
        void SetNote(string name, string value);
    }

    /// <summary>What to do about something the page said.</summary>
    internal sealed class Act
    {
        /// <summary>Say this to the page...</summary>
        public JsonObject Say;
        /// <summary>...or, without that, load the TV app of the server in use.</summary>
        public bool Go => Say == null;
    }

    /// <summary>
    /// The box at home (an outpost, docs/outposts.md): a small server in the
    /// household's own home that keeps part of what the main server has, and
    /// plays it without internet too. In the home the app uses the box, and
    /// otherwise the main server.
    ///
    /// The TV app comes from the server itself, so there is a page of the main
    /// server and one of the box, and neither can ask the other server
    /// anything. The shell finds the box, signs in there, keeps both sign-ins
    /// and gives a page its own when it starts. The page of the server that is
    /// shown renews its sign-in and says so; the main server's is renewed here
    /// while the box is shown. Two uses of the same refresh token would sign
    /// the user out on every device.
    ///
    /// The desktop app's TV mode does the same in Rust: the messages are
    /// listed in clients/desktop/src-tauri/src/tv_home.rs, and home.rs has the
    /// reasons. ../src/lib/home.ts is the page's side of both. tests/ runs
    /// this file on a PC.
    ///
    /// Everything here is called on the UI thread.
    /// </summary>
    internal sealed class Home
    {
        /// <summary>The longest the app waits for the box before it uses the main server.</summary>
        public static readonly TimeSpan FindWait = TimeSpan.FromMilliseconds(1500);
        /// <summary>The same while the box is in use: one that is only busy isn't left.</summary>
        public static readonly TimeSpan BusyWait = TimeSpan.FromSeconds(3);
        /// <summary>What the box signs, before who asks, where, and the number
        /// it was asked with (internal/linkshare/home.go).</summary>
        private const string ProofText = "onscreen outpost at home\n";
        private static readonly TimeSpan RequestWait = TimeSpan.FromSeconds(20);
        private static readonly TimeSpan MainWait = TimeSpan.FromSeconds(5);
        private const int SignInTries = 20;
        /// <summary>The main server's sign-in is renewed after this long while
        /// the box is used. It lasts 30 days, and each renewal is a chance to
        /// lose the answer.</summary>
        private const long RenewAfterMs = 24 * 60 * 60 * 1000;
        /// <summary>How long an access token is sure to work (it lasts an hour).</summary>
        private const long AccessMs = 50 * 60 * 1000;
        /// <summary>How long the box is left alone after its page couldn't be
        /// used. Twice as long each time.</summary>
        private static readonly TimeSpan Avoid = TimeSpan.FromMinutes(10);

        private const string NoteBox = "box";
        private const string NoteDevice = "device_id";
        private const string NoteMissed = "missed";
        /// <summary>Signed out on the main server while its page wasn't there:
        /// it has to be told, or it would come back with a sign-in that is over.</summary>
        private const string NoteOut = "signed_out";

        private static readonly HttpClient Http = new HttpClient(new HttpClientHandler
        {
            // A redirect would take a token or a code somewhere else.
            AllowAutoRedirect = false,
            UseCookies = false,
        })
        { Timeout = Timeout.InfiniteTimeSpan };

        private readonly IHomeStore store;
        private readonly Func<string, Task<bool>> hasTvApp;
        private readonly Func<string, bool> allowed;
        // Held while the main server's sign-in is renewed here, and while the
        // page changes: then it is the page's to renew.
        private readonly SemaphoreSlim renewing = new SemaphoreSlim(1, 1);
        private readonly SemaphoreSlim looking = new SemaphoreSlim(1, 1);
        private string device;
        private string boxAt;
        private string foundAt;
        private bool checking;
        private bool told;
        private DateTimeOffset avoidUntil;
        private TimeSpan avoid = Avoid;
        // The box threw the sign-in out. Another one waits for the next start:
        // if that fared the same, the app would change back and forth for good.
        private bool refused;

        /// <summary>How long to wait between two questions whether the account is on the box yet.</summary>
        internal TimeSpan PollWait = TimeSpan.FromSeconds(1);

        /// <param name="hasTvApp">Whether the server at an address has a TV app to show.</param>
        /// <param name="allowed">Which addresses the app goes to by itself; a test has its servers elsewhere.</param>
        public Home(IHomeStore store, string device, Func<string, Task<bool>> hasTvApp, Func<string, bool> allowed = null)
        {
            this.store = store;
            this.device = device;
            this.hasTvApp = hasTvApp;
            this.allowed = allowed ?? IsHomeAddress;
        }

        public Slot Active { get; private set; } = Slot.Main;

        /// <summary>The address of the server whose page is shown.</summary>
        public string Server => Active == Slot.Box ? boxAt : store.MainServer;

        internal HomeBox KnownBox => HomeBox.Parse(Json.Parse(store.Note(NoteBox)));

        private bool OutUntold => Active == Slot.Main && store.Note(NoteOut) != null;

        /// <summary>What the page's address says beside the server: that there
        /// is somebody to talk to about the box, whether a sign-in waits here,
        /// and the name of the box when it is the box's page.</summary>
        public string PageParams()
        {
            string q = "&home=1";
            if (OutUntold || store.Read(Active) != null) q += "&signin=1";
            if (Active == Slot.Box) q += "&box=" + Uri.EscapeDataString(KnownBox?.Name ?? "");
            return q;
        }

        // ── Which server ────────────────────────────────────────────────────

        /// <summary>Never as somebody else: both sign-ins have to be the same
        /// person's.</summary>
        private bool SamePerson()
        {
            SignIn main = store.Read(Slot.Main), box = store.Read(Slot.Box);
            return main != null && box != null && main.UserId.Length > 0 && main.UserId == box.UserId &&
                main.Refresh.Length > 0 && box.Refresh.Length > 0;
        }

        /// <summary>Which of the two to use now. Without a box nothing is
        /// asked, and it costs no time.</summary>
        private async Task<Slot> ChooseAsync(TimeSpan wait)
        {
            HomeBox box = KnownBox;
            if (box == null || !SamePerson() || DateTimeOffset.Now < avoidUntil) return Slot.Main;
            string at = await FindAsync(box, wait);
            if (at == null) return Slot.Main;
            foundAt = at;
            return Slot.Box;
        }

        /// <summary>Choose, and go by it from now on: when the app starts.</summary>
        public async Task DecideAsync()
        {
            try
            {
                Use(await ChooseAsync(FindWait));
            }
            catch (Exception)
            {
                Use(Slot.Main);
            }
        }

        /// <summary>Whatever goes wrong with the box, the app goes on without it.</summary>
        private static async Task<List<Act>> Try(Func<Task<List<Act>>> what)
        {
            try
            {
                return await what();
            }
            catch (Exception)
            {
                return new List<Act>();
            }
        }

        private void Use(Slot to)
        {
            if (to == Slot.Box && foundAt != null) boxAt = foundAt;
            Active = to == Slot.Box && boxAt == null ? Slot.Main : to;
        }

        /// <summary>The page is about to start over on the other server. It has
        /// no renewal of its own under way any more, and this waits for the one
        /// that the shell may have.</summary>
        private async Task<bool> ChangeAsync(Slot to)
        {
            await renewing.WaitAsync();
            try
            {
                if (to == Slot.Box && !SamePerson()) return false;
                Use(to);
                return Active == to;
            }
            finally
            {
                renewing.Release();
            }
        }

        // ── What the page says ──────────────────────────────────────────────

        /// <summary>A "home" message of the page that is shown.</summary>
        public Task<List<Act>> HandleAsync(JsonObject m) => Try(() => AnswerAsync(m));

        private async Task<List<Act>> AnswerAsync(JsonObject m)
        {
            SignIn Said() => SignIn.FromPair(Json.Value(m, "pair"), Json.Number(m, "at"));
            switch (Json.Text(m, "op"))
            {
                case "hello":
                {
                    bool signedOut = OutUntold;
                    if (signedOut) store.SetNote(NoteOut, null);
                    SignIn kept = store.Read(Active);
                    JsonObject answer = Op("signIn");
                    Json.Set(answer, "out", signedOut);
                    Json.Set(answer, "keep", kept != null);
                    if (kept != null)
                    {
                        answer["pair"] = kept.ToPair();
                        answer["at"] = JsonValue.CreateNumberValue(kept.At);
                    }
                    HomeBox box = Active == Slot.Box ? KnownBox : null;
                    if (box != null)
                    {
                        // What the page needs to ask the box for its proof
                        // itself, before it sends anything there after a sleep.
                        var prove = new JsonObject();
                        Json.Set(prove, "key", box.Key);
                        Json.Set(prove, "person", box.Person);
                        Json.Set(prove, "at", boxAt);
                        answer["prove"] = prove;
                    }
                    return Say(answer);
                }
                case "tokens":
                {
                    SignIn s = Said();
                    if (s == null) break;
                    // Nothing to keep the main server's for without a box: its page has it.
                    if (Active == Slot.Main && KnownBox == null) store.Keep(Slot.Main, null);
                    else Keep(Active, s);
                    break;
                }
                case "look" when Active == Slot.Main:
                    return await LookAsync(m, Said());
                case "check" when !checking: // whoever asks meanwhile gets the same answer
                    checking = true;
                    try
                    {
                        return await CheckAsync();
                    }
                    finally
                    {
                        checking = false;
                    }
                case "move":
                    return await ChangeAsync(Slot.Box) ? new List<Act> { new Act() } : Say(Op("stay"));
                case "idle":
                    return await GoMainAsync();
                case "signedOut" when Active == Slot.Main:
                    SignOut();
                    break;
                case "signedOut" when Json.IsTrue(m, "rejected"):
                    // The box alone doesn't know it any more.
                    store.Keep(Slot.Box, null);
                    refused = true;
                    return await GoMainAsync();
                case "signedOut":
                    Forget();
                    return await GoMainAsync();
            }
            return new List<Act>();
        }

        /// <summary>The server that is shown gives no answer, or the network
        /// changed.</summary>
        private async Task<List<Act>> CheckAsync()
        {
            // Both at once: when the box is gone, somebody is waiting.
            Task<bool> main = Active == Slot.Box ? MainAnswersAsync() : Task.FromResult(false);
            Slot to = await ChooseAsync(Active == Slot.Box ? BusyWait : FindWait);
            if (to == Slot.Box && (Active == Slot.Main || foundAt != boxAt)) return Say(Ready(true));
            // The page comes from the server: with neither of them there, the
            // one that is on the screen is better than none.
            if (to != Slot.Main || Active != Slot.Box || !await main) return new List<Act>();
            JsonObject leave = Op("leave");
            Json.Set(leave, "gone", true);
            return Say(leave);
        }

        private async Task<bool> MainAnswersAsync()
        {
            Reply r = await CallAsync(HttpMethod.Get, store.MainServer + "/api/v1/system/capabilities", null, null, MainWait);
            return r?.Status == 200;
        }

        /// <summary>The box's page didn't come up, or never said hello.</summary>
        public async Task<List<Act>> UnusableAsync()
        {
            LeaveAlone();
            return await GoMainAsync();
        }

        private void LeaveAlone()
        {
            avoidUntil = DateTimeOffset.Now + avoid;
            avoid += avoid;
        }

        /// <summary>Signed out on both, or another server: nothing is left of the two.</summary>
        public void Forget()
        {
            bool onBox = Active == Slot.Box;
            SignOut();
            if (onBox) store.SetNote(NoteOut, "1");
        }

        private async Task<List<Act>> GoMainAsync()
        {
            await ChangeAsync(Slot.Main);
            return new List<Act> { new Act() };
        }

        private static List<Act> Say(JsonObject what) => new List<Act> { new Act { Say = what } };

        private static JsonObject Op(string op)
        {
            var o = new JsonObject();
            Json.Set(o, "type", "home");
            Json.Set(o, "op", op);
            return o;
        }

        private static JsonObject Ready(bool ready)
        {
            JsonObject o = Op("ready");
            Json.Set(o, "ready", ready);
            Json.Set(o, "keep", true);
            return o;
        }

        // ── The two sign-ins ────────────────────────────────────────────────

        private void Keep(Slot slot, SignIn s)
        {
            if (slot == Slot.Box && KnownBox == null) return; // forgotten meanwhile
            store.Keep(slot, s);
            // The app belongs to one person at a time: with somebody else on
            // one of the two, the other sign-in is over.
            Slot other = slot == Slot.Main ? Slot.Box : Slot.Main;
            SignIn o = store.Read(other);
            if (o != null && o.UserId != s.UserId) End(other, o);
        }

        /// <summary>Drop a sign-in, and end it on its server if that can be reached.</summary>
        private void End(Slot slot, SignIn s)
        {
            HomeBox box = KnownBox;
            string main = store.MainServer;
            store.Keep(slot, null);
            _ = EndThereAsync(slot, s, main, box);
        }

        private async Task EndThereAsync(Slot slot, SignIn s, string main, HomeBox box)
        {
            // The box has to prove itself first, as always.
            string server = slot == Slot.Main ? main : box == null ? null : await FindAsync(box, FindWait);
            if (server != null) await EndAtAsync(server, s);
        }

        private static async Task EndAtAsync(string server, SignIn s)
        {
            if (s.Refresh.Length == 0) return;
            var body = new JsonObject();
            Json.Set(body, "refresh_token", s.Refresh);
            await CallAsync(HttpMethod.Post, server + "/api/v1/auth/logout", s.Access, body, RequestWait);
        }

        /// <summary>The user signed out, and a sign-in is still stored here.</summary>
        public bool NotRemoved { get; private set; }

        /// <summary>By the user. The page has ended the session of the server it
        /// shows; this ends the other.</summary>
        private void SignOut()
        {
            Slot other = Active == Slot.Main ? Slot.Box : Slot.Main;
            SignIn o = store.Read(other);
            if (o != null) End(other, o);
            ForgetAll();
            NotRemoved = store.Read(Slot.Main) != null || store.Read(Slot.Box) != null;
        }

        private void ForgetAll()
        {
            ForgetBox();
            store.Keep(Slot.Main, null);
            // Whoever signs in next starts afresh.
            told = false;
            refused = false;
            avoidUntil = default(DateTimeOffset);
            avoid = Avoid;
        }

        private void ForgetBox()
        {
            store.SetNote(NoteBox, null);
            store.Keep(Slot.Box, null);
            foundAt = null;
        }

        // ── Asking the main server ──────────────────────────────────────────

        /// <summary>The page of the main server asked it for the boxes.</summary>
        private async Task<List<Act>> LookAsync(JsonObject m, SignIn main)
        {
            var nothing = new List<Act>();
            if (main == null) return nothing;
            await looking.WaitAsync();
            try
            {
                string name = Json.Text(m, "device");
                if (name.Length > 0) device = name;
                Keep(Slot.Main, main);
                bool ready = await LearnAsync(Json.Array(m, "homes"), main) == Learned.Ready;
                if (ready && !await hasTvApp(foundAt))
                {
                    LeaveAlone();
                    ready = false;
                }
                if (store.Read(Slot.Box) == null)
                {
                    // Not signed in there: the page goes on as if there was no box.
                    store.Keep(Slot.Main, null);
                    return nothing;
                }
                return Say(Ready(ready));
            }
            finally
            {
                looking.Release();
            }
        }

        /// <summary>The page shows the box: what does the main server say about
        /// it? Its sign-in is renewed on the way, which is what keeps it from
        /// running out however long the box is used.</summary>
        public Task<List<Act>> LookFromBoxAsync() => Try(AskMainAsync);

        private async Task<List<Act>> AskMainAsync()
        {
            var nothing = new List<Act>();
            await looking.WaitAsync();
            try
            {
                SignIn main = store.Read(Slot.Main);
                string server = store.MainServer;
                if (Active != Slot.Box || main == null || main.Refresh.Length == 0 || server == null) return nothing;
                long age = Math.Max(0, Now() - main.At);
                if (age >= AccessMs && age < RenewAfterMs) return nothing; // asked not long ago
                Reply answer = age >= AccessMs ? null : await CallAsync(HttpMethod.Get, server + "/api/v1/outposts/home", main.Access, null, RequestWait);
                if (age >= AccessMs || (answer?.Status == 401 && answer.IsOwnError))
                {
                    Renewed r = await RenewMainAsync(server);
                    if (r.Rejected)
                    {
                        // The box goes with it.
                        ForgetAll();
                        store.SetNote(NoteOut, "1");
                        return Say(Op("leave"));
                    }
                    if (r.SignIn == null) return nothing;
                    main = r.SignIn;
                    answer = await CallAsync(HttpMethod.Get, server + "/api/v1/outposts/home", main.Access, null, RequestWait);
                }
                // A server without boxes. Any other 404 is somebody else's: a
                // proxy in front of a server that is down, say, and just then
                // the box is needed.
                JsonArray homes = answer?.Status == 404 && answer.IsOwnError ? new JsonArray()
                    : answer?.Status == 200 && answer.Data?.ValueType == JsonValueType.Array ? answer.Data.GetArray() : null;
                if (homes == null) return nothing;
                return await LearnAsync(homes, main) == Learned.Leave ? Say(Op("leave")) : nothing;
            }
            finally
            {
                looking.Release();
            }
        }

        /// <summary>The new sign-in, or a refusal, or neither: no verdict
        /// (offline, a time-out, a server that is starting).</summary>
        private struct Renewed
        {
            public SignIn SignIn;
            public bool Rejected;
        }

        /// <summary>Only while the box is shown: otherwise the page does it.</summary>
        private async Task<Renewed> RenewMainAsync(string server)
        {
            await renewing.WaitAsync();
            try
            {
                // Read under the lock: what was read before may have been used since.
                SignIn old = store.Read(Slot.Main);
                if (Active != Slot.Box || old == null || old.Refresh.Length == 0) return default(Renewed);
                var body = new JsonObject();
                Json.Set(body, "refresh_token", old.Refresh);
                Reply r = await CallAsync(HttpMethod.Post, server + "/api/v1/auth/refresh", null, body, RequestWait);
                if (r == null) return default(Renewed);
                if ((r.Status == 401 || r.Status == 403) && r.IsOwnError) return new Renewed { Rejected = true };
                if (r.Status != 200 || !r.IsJson) return default(Renewed); // or the page of a hotel's Wi-Fi
                // Later than the old one whatever the clock does: the page goes by it.
                SignIn made = SignIn.FromPair(r.Data, Math.Max(Now(), old.At + 1));
                // Renewed, and the answer was lost on the way. To use the old
                // one again would sign the user out on every device.
                if (made == null) return new Renewed { Rejected = true };
                store.Keep(Slot.Main, made);
                return new Renewed { SignIn = made };
            }
            finally
            {
                renewing.Release();
            }
        }

        private enum Learned { Nothing, Ready, Leave }

        private async Task<Learned> LearnAsync(JsonArray answer, SignIn main)
        {
            HomeBox known = KnownBox;
            bool shown = Active == Slot.Box;
            List<HomeBox> homes = answer.Select(HomeBox.Parse).ToList();
            if (homes.Contains(null)) return Learned.Nothing; // that isn't an answer
            HomeBox h = homes.FirstOrDefault(x => x.Near == true) ?? homes.FirstOrDefault(x => x.Id == known?.Id) ?? homes.FirstOrDefault();
            if (h == null)
            {
                ForgetBox();
                return shown ? Learned.Leave : Learned.Nothing;
            }
            // Another box, or one that was set up again.
            bool replaced = known != null && known.Key != h.Key;
            if (replaced) ForgetBox();
            h.Person = main.UserId;
            store.SetNote(NoteBox, h.Stringify());
            // It is in use, or was a moment ago: nothing to look for.
            if (shown) return replaced ? Learned.Leave : Learned.Ready;
            if (h.Near == false || main.UserId.Length == 0 || main.Refresh.Length == 0) return Learned.Nothing;
            string at = await FindAsync(h, FindWait + FindWait);
            if (at == null)
            {
                // Whoever looks after the box sees which console can't reach it.
                if (!told && h.Addresses.Count > 0) await TellAsync(h, false, main);
                return Learned.Nothing;
            }
            if (store.Note(NoteMissed) != null) await TellAsync(h, true, main);
            foundAt = at;
            if (!SamePerson())
            {
                if (refused) return Learned.Nothing;
                SignIn made = await SignInAsync(at, h.Id, main);
                if (made == null) return Learned.Nothing;
                // Who is signed in on the main server may have changed meanwhile.
                SignIn now = store.Read(Slot.Main);
                if (now == null || now.UserId != made.UserId || made.UserId != main.UserId)
                {
                    await EndAtAsync(at, made);
                    return Learned.Nothing;
                }
                store.Keep(Slot.Box, made);
            }
            return SamePerson() ? Learned.Ready : Learned.Nothing;
        }

        /// <summary>Tell the main server whether this console could reach the
        /// box. A console never leaves the home, so that counts even where the
        /// server can't tell.</summary>
        private async Task TellAsync(HomeBox box, bool reached, SignIn main)
        {
            string id = store.Note(NoteDevice);
            if (id == null)
            {
                id = Nonce();
                store.SetNote(NoteDevice, id);
            }
            var body = new JsonObject();
            Json.Set(body, "device_id", id);
            Json.Set(body, "device", device);
            Json.Set(body, "address", box.Addresses.FirstOrDefault() ?? "");
            Json.Set(body, "reached", reached);
            Json.Set(body, "stays", true);
            Reply r = await CallAsync(HttpMethod.Post, store.MainServer + "/api/v1/outposts/" + Uri.EscapeDataString(box.Id) + "/tried", main.Access, body, RequestWait);
            if (r == null || r.Status >= 300) return; // the next time
            told = !reached;
            store.SetNote(NoteMissed, reached ? null : "1");
        }

        /// <summary>Sign in on the box as the one who is signed in on the main
        /// server: the box makes a code, and the app approves it there. It says
        /// which box the code is for: a fake one could pass on a code of the
        /// main server, and be signed in there.</summary>
        private async Task<SignIn> SignInAsync(string at, string outpost, SignIn main)
        {
            Reply code = await CallAsync(HttpMethod.Post, at + "/api/v1/auth/pair/code", null, new JsonObject(), RequestWait);
            JsonObject made = code != null && code.Status < 300 ? Json.Object(code.Data) : null;
            if (made == null || !Json.IsTrue(made, "on_main") || outpost.Length == 0) return null;
            var claim = new JsonObject();
            Json.Set(claim, "pin", Json.Text(made, "pin"));
            Json.Set(claim, "device_name", device);
            Json.Set(claim, "outpost", outpost);
            Reply claimed = await CallAsync(HttpMethod.Post, store.MainServer + "/api/v1/auth/pair/claim", main.Access, claim, RequestWait);
            if (claimed?.Status != 200) return null;
            for (int i = 0; i < SignInTries; i++)
            {
                Reply got = await CallAsync(HttpMethod.Get, at + "/api/v1/auth/pair/poll", Json.Text(made, "device_token"), null, RequestWait);
                if (got?.Status == 200) return SignIn.FromPair(got.Data, Now());
                if (got?.Status != 202) return null;
                await Task.Delay(PollWait); // the account is still on its way there
            }
            return null;
        }

        // ── Finding it ──────────────────────────────────────────────────────

        /// <summary>The first of its addresses at which the box answers, or null.</summary>
        internal async Task<string> FindAsync(HomeBox box, TimeSpan wait)
        {
            byte[] key = Unhex(box.Key);
            if (key == null) return null;
            List<Task<string>> asked = box.Addresses.Where(allowed).Select(async a => await ProvesAsync(a, key, box.Person, wait) ? a : null).ToList();
            Task late = Task.Delay(wait);
            while (asked.Count > 0)
            {
                Task done = await Task.WhenAny(asked.Cast<Task>().Concat(new[] { late }));
                if (done == late) return null;
                var said = (Task<string>)done;
                if (said.Result != null) return said.Result;
                asked.Remove(said);
            }
            return null;
        }

        /// <summary>Whether the server at an address is the box: another one in
        /// some other network can have the same address, and is told nothing.</summary>
        private static async Task<bool> ProvesAsync(string at, byte[] key, string person, TimeSpan wait)
        {
            string nonce = Nonce();
            string url = at + "/api/v1/outpost/hello?person=" + Uri.EscapeDataString(person) + "&at=" + Uri.EscapeDataString(at) + "&nonce=" + nonce;
            Reply r = await CallAsync(HttpMethod.Get, url, null, null, wait);
            JsonObject said = r?.Status == 200 ? Json.Object(r.Data) : null;
            return said != null && Json.Text(said, "proof") == Proof(key, person, at, nonce);
        }

        internal static string Proof(byte[] key, string person, string at, string nonce)
        {
            using (var h = new HMACSHA256(key))
            {
                return Hex(h.ComputeHash(Encoding.UTF8.GetBytes(ProofText + person + "\n" + at + "\n" + nonce)));
            }
        }

        /// <summary>Only addresses in a home: whatever the answer says, the app
        /// goes nowhere else by itself.</summary>
        internal static bool IsHomeAddress(string a)
        {
            if (!Uri.TryCreate(a, UriKind.Absolute, out Uri u) || u.Scheme != "http") return false;
            if (!IPAddress.TryParse(u.Host.Trim('[', ']'), out IPAddress ip)) return false;
            byte[] b = ip.GetAddressBytes();
            bool inHome = ip.AddressFamily == AddressFamily.InterNetwork
                ? b[0] == 10 || (b[0] == 172 && b[1] >= 16 && b[1] <= 31) || (b[0] == 192 && b[1] == 168)
                : (b[0] & 0xfe) == 0xfc;
            // Nothing but scheme, address and port, as the server writes it.
            return inHome && a == "http://" + u.Host + ":" + u.Port;
        }

        private sealed class Reply
        {
            public int Status;
            /// <summary>It says that it is JSON.</summary>
            public bool IsJson;
            /// <summary>An error of an OnScreen server, and not of something in front of it.</summary>
            public bool IsOwnError;
            /// <summary>The answer without its envelope; null when that isn't JSON.</summary>
            public IJsonValue Data;
        }

        /// <summary>One request; null when it gets no answer.</summary>
        private static async Task<Reply> CallAsync(HttpMethod method, string url, string bearer, JsonObject body, TimeSpan wait)
        {
            using (var cts = new CancellationTokenSource(wait))
            using (var req = new HttpRequestMessage(method, url))
            {
                req.Headers.CacheControl = new CacheControlHeaderValue { NoCache = true, NoStore = true };
                if (bearer != null) req.Headers.Authorization = new AuthenticationHeaderValue("Bearer", bearer);
                if (body != null) req.Content = new StringContent(body.Stringify(), Encoding.UTF8, "application/json");
                try
                {
                    using (HttpResponseMessage resp = await Http.SendAsync(req, HttpCompletionOption.ResponseContentRead, cts.Token))
                    {
                        JsonObject o = Json.Object(Json.Parse(await resp.Content.ReadAsStringAsync()));
                        bool json = resp.Content.Headers.ContentType?.MediaType == "application/json";
                        return new Reply
                        {
                            Status = (int)resp.StatusCode,
                            IsJson = json,
                            IsOwnError = json && o != null && Json.Value(o, "error") != null,
                            Data = o == null ? null : Json.Value(o, "data"),
                        };
                    }
                }
                catch (Exception)
                {
                    return null; // no answer, or not in time
                }
            }
        }

        private static long Now() => DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();

        /// <summary>32 hexadecimal digits that nobody can guess.</summary>
        private static string Nonce()
        {
            var b = new byte[16];
            using (RandomNumberGenerator r = RandomNumberGenerator.Create()) r.GetBytes(b);
            return Hex(b);
        }

        private static string Hex(byte[] b) => BitConverter.ToString(b).Replace("-", "").ToLowerInvariant();

        internal static byte[] Unhex(string s)
        {
            if (s.Length != 64 || !s.All(Uri.IsHexDigit)) return null;
            return Enumerable.Range(0, 32).Select(i => Convert.ToByte(s.Substring(2 * i, 2), 16)).ToArray();
        }
    }

    /// <summary>JSON that may be anything: what isn't there, or is something
    /// else, is empty.</summary>
    internal static class Json
    {
        public static IJsonValue Parse(string s) => s != null && JsonValue.TryParse(s, out JsonValue v) ? v : null;
        public static JsonObject Object(IJsonValue v) => v?.ValueType == JsonValueType.Object ? v.GetObject() : null;
        public static IJsonValue Value(JsonObject o, string k) => o.TryGetValue(k, out IJsonValue v) ? v : null;
        public static string Text(JsonObject o, string k) => Value(o, k)?.ValueType == JsonValueType.String ? o.GetNamedString(k) : "";
        public static long Number(JsonObject o, string k) => Value(o, k)?.ValueType == JsonValueType.Number ? (long)o.GetNamedNumber(k) : 0;
        public static bool IsTrue(JsonObject o, string k) => Value(o, k)?.ValueType == JsonValueType.Boolean && o.GetNamedBoolean(k);
        public static JsonArray Array(JsonObject o, string k) => Value(o, k)?.ValueType == JsonValueType.Array ? o.GetNamedArray(k) : new JsonArray();
        public static void Set(JsonObject o, string k, string v) => o[k] = JsonValue.CreateStringValue(v);
        public static void Set(JsonObject o, string k, bool v) => o[k] = JsonValue.CreateBooleanValue(v);
    }
}
