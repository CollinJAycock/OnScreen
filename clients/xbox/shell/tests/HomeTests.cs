// The cases of the LG app's lib/home.test.ts, as the shell has them, and the
// ones of the messages between the page and the shell. The desktop app has the
// same ones in clients/desktop/src-tauri/src/home_test.rs.
using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.IO;
using System.Linq;
using System.Net;
using System.Net.Security;
using System.Net.Sockets;
using System.Reflection;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using Windows.Data.Json;

namespace OnScreen.Xbox.Tests
{
    [AttributeUsage(AttributeTargets.Method)]
    internal sealed class TestAttribute : Attribute { }

    internal static class Program
    {
        private static async Task<int> Main()
        {
            int failed = 0;
            foreach (MethodInfo t in typeof(HomeTests).GetMethods().Where(m => m.GetCustomAttribute<TestAttribute>() != null))
            {
                try
                {
                    await (Task)t.Invoke(new HomeTests(), null);
                    Console.WriteLine("ok   " + t.Name);
                }
                catch (Exception e)
                {
                    failed++;
                    Console.WriteLine("FAIL " + t.Name + "\n     " + (e.InnerException ?? e));
                }
            }
            Console.WriteLine(failed == 0 ? "all passed" : failed + " failed");
            return failed;
        }
    }

    internal sealed class Seen
    {
        public string What;
        public string Bearer = "";
        /// <summary>What the app calls itself.</summary>
        public string Name = "";
        public JsonObject Body = new JsonObject();
    }

    /// <summary>A server on this computer. It answers from Routes ("GET /path"),
    /// and /outpost/hello with the proof for Key if that is set.</summary>
    internal sealed class Server
    {
        /// <summary>What a proxy in front of a stopped server says, or a hotel's Wi-Fi.</summary>
        public const string Page = "<h1>Not here</h1>";
        /// <summary>It closes the connection in the place of an answer.</summary>
        public const int Lost = 0;
        public readonly string At;
        public string Key;
        /// <summary>How long it takes to answer.</summary>
        public int SlowMs;
        private readonly TcpListener listener = new TcpListener(IPAddress.Loopback, 0);
        private readonly Dictionary<string, Queue<(int, string)>> routes = new Dictionary<string, Queue<(int, string)>>();
        private readonly List<Seen> seen = new List<Seen>();

        private readonly X509Certificate2 certificate;

        /// <param name="https">With a certificate of its own, which nothing here
        /// trusts: as with a home's private CA.</param>
        public Server(bool https = false)
        {
            listener.Start();
            if (https) certificate = OwnCertificate();
            At = (https ? "https://" : "http://") + listener.LocalEndpoint;
            _ = Task.Run(async () =>
            {
                while (true)
                {
                    TcpClient c = await listener.AcceptTcpClientAsync();
                    _ = Task.Run(() => Answer(c));
                }
            });
        }

        private static X509Certificate2 OwnCertificate()
        {
            using (RSA key = RSA.Create(2048))
            {
                var wanted = new CertificateRequest("CN=OnScreen test CA", key, HashAlgorithmName.SHA256, RSASignaturePadding.Pkcs1);
                var names = new SubjectAlternativeNameBuilder();
                names.AddIpAddress(IPAddress.Loopback);
                wanted.CertificateExtensions.Add(names.Build());
                using (X509Certificate2 made = wanted.CreateSelfSigned(DateTimeOffset.Now.AddDays(-1), DateTimeOffset.Now.AddDays(1)))
                {
                    // Windows serves only with a key that it has loaded itself.
                    return X509CertificateLoader.LoadPkcs12(made.Export(X509ContentType.Pfx), null);
                }
            }
        }

        /// <summary>What it answers from now on; the last of them again and again.</summary>
        public void On(string what, params (int, string)[] answers)
        {
            lock (routes) routes[what] = new Queue<(int, string)>(answers);
        }

        public List<Seen> Calls { get { lock (seen) return seen.ToList(); } }
        public int Count(string what) => Calls.Count(s => s.What == what);
        public Seen Last(string what) => Calls.Last(s => s.What == what);
        public void ForgetCalls() { lock (seen) seen.Clear(); }

        private void Answer(TcpClient c)
        {
            using (c)
            {
                Thread.Sleep(SlowMs);
                Stream s = c.GetStream();
                if (certificate != null)
                {
                    var tls = new SslStream(s);
                    try
                    {
                        tls.AuthenticateAsServer(certificate);
                    }
                    catch (Exception)
                    {
                        return; // it doesn't trust this one
                    }
                    s = tls;
                }
                var r = new StreamReader(s, new UTF8Encoding(false));
                string[] first = (r.ReadLine() ?? "").Split(' ');
                if (first.Length < 2) return;
                var one = new Seen();
                int length = 0;
                for (string h = r.ReadLine(); !string.IsNullOrEmpty(h); h = r.ReadLine())
                {
                    string value = h.Substring(h.IndexOf(':') + 1).Trim();
                    if (h.StartsWith("Authorization:", StringComparison.OrdinalIgnoreCase)) one.Bearer = value.Replace("Bearer ", "");
                    if (h.StartsWith("User-Agent:", StringComparison.OrdinalIgnoreCase)) one.Name = value;
                    if (h.StartsWith("Content-Length:", StringComparison.OrdinalIgnoreCase)) length = int.Parse(value);
                    if (h.StartsWith("Cookie:", StringComparison.OrdinalIgnoreCase)) one.Bearer = "a cookie";
                }
                var body = new char[length];
                r.ReadBlock(body, 0, length);
                if (length > 0) one.Body = JsonObject.Parse(new string(body));
                var url = new Uri("http://x" + first[1]);
                one.What = first[0] + " " + url.AbsolutePath;
                lock (seen) seen.Add(one);
                (int status, string data) = (404, "\"not found\"");
                if (url.AbsolutePath == "/api/v1/outpost/hello" && Key != null)
                {
                    Dictionary<string, string> q = url.Query.TrimStart('?').Split('&').Select(p => p.Split('=')).ToDictionary(p => p[0], p => Uri.UnescapeDataString(p[1]));
                    (status, data) = (200, "{\"proof\":\"" + Home.Proof(Home.Unhex(Key), q["person"], q["at"], q["nonce"]) + "\"}");
                }
                else
                {
                    lock (routes)
                    {
                        if (routes.TryGetValue(one.What, out Queue<(int, string)> a)) (status, data) = a.Count > 1 ? a.Dequeue() : a.Peek();
                    }
                }
                if (status == Lost) return;
                // Something in front of the server answers, or its own error has an "error".
                bool page = data == Page;
                string extra = status >= 300 && status < 400 ? "Location: " + data + "\r\n" : "Content-Type: " + (page ? "text/html" : "application/json") + "\r\n";
                byte[] text = Encoding.UTF8.GetBytes(page ? Page : "{\"" + (status < 400 ? "data" : "error") + "\":" + (status >= 300 && status < 400 ? "null" : data) + "}");
                byte[] head = Encoding.UTF8.GetBytes("HTTP/1.1 " + status + " X\r\n" + extra + (status == 204 ? "" : "Content-Length: " + text.Length + "\r\n") + "Connection: close\r\n\r\n");
                s.Write(head, 0, head.Length);
                if (status != 204) s.Write(text, 0, text.Length);
            }
        }
    }

    /// <summary>What survives a restart of the app.</summary>
    internal sealed class Memory : IHomeStore
    {
        /// <summary>The disk is full.</summary>
        public bool Full;
        /// <summary>And nothing on it can be deleted.</summary>
        public bool Stuck;
        public readonly Dictionary<Slot, SignIn> SignIns = new Dictionary<Slot, SignIn>();
        public readonly Dictionary<string, string> Notes = new Dictionary<string, string>();
        public string MainServer { get; set; }
        public SignIn Read(Slot slot) => SignIns.TryGetValue(slot, out SignIn s) ? s : null;
        public void Keep(Slot slot, SignIn s) { if (Stuck) return; if (s == null || Full) SignIns.Remove(slot); else SignIns[slot] = s; }
        public string Note(string name) => Notes.TryGetValue(name, out string v) ? v : null;
        public void SetNote(string name, string value) { if (value == null || Full) Notes.Remove(name); else Notes[name] = value; }
    }

    internal sealed class HomeTests
    {
        private const string KEY = "0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f";
        private const long Hour = 60 * 60 * 1000;
        private const string Capabilities = "GET /api/v1/system/capabilities";
        /// <summary>An OnScreen server's own answer to that.</summary>
        private const string ItsOwn = "{\"server\":{\"name\":\"OnScreen\"},\"features\":{}}";
        private readonly Server main = new Server();
        private readonly Server box = new Server { Key = KEY };
        private readonly Memory kept = new Memory();
        private bool tvApp = true;

        public HomeTests()
        {
            kept.MainServer = main.At;
            main.On("GET /api/v1/outposts/home", (200, "[" + Answer() + "]"));
            main.On("POST /api/v1/outposts/o1/tried", (204, "null"));
            main.On("POST /api/v1/auth/pair/claim", (200, "{}"));
            main.On("POST /api/v1/auth/logout", (204, "null"));
            main.On("POST /api/v1/auth/refresh", (200, Pair("anna", 2)));
            main.On(Capabilities, (200, ItsOwn));
            box.On("POST /api/v1/auth/pair/code", (201, "{\"pin\":\"123456\",\"device_token\":\"device\",\"on_main\":true}"));
            box.On("GET /api/v1/auth/pair/poll", (202, "null"), (200, Pair("anna", 1)));
            box.On("POST /api/v1/auth/logout", (204, "null"));
        }

        /// <summary>The app is started (again).</summary>
        private Home App() => new Home(kept, "Xbox", _ => Task.FromResult(tvApp), a => a.StartsWith("http://127.0.0.1:") || a.StartsWith("http://10.255.255.1:"))
        {
            PollWait = TimeSpan.FromMilliseconds(5),
            TryAgain = TimeSpan.FromMilliseconds(100),
            RenewAgain = Enumerable.Repeat(TimeSpan.FromMilliseconds(10), 3).ToArray(),
        };

        private static string Pair(string user, int n) =>
            "{\"access_token\":\"access-" + user + "-" + n + "\",\"refresh_token\":\"refresh-" + user + "-" + n + "\",\"asset_token\":\"asset\",\"user_id\":\"" + user + "\",\"username\":\"" + user + "\",\"is_admin\":false}";

        /// <summary>One entry of the main server's answer. The first address is nobody's.</summary>
        private string Answer(string near = "true", string key = KEY, string at = null) =>
            "{\"id\":\"o1\",\"name\":\"Cabin & co\",\"key\":\"" + key + "\",\"addresses\":[\"http://127.0.0.1:1\",\"" + (at ?? box.At) + "\"],\"near\":" + near + "}";

        private static long Now() => DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();

        private static async Task<JsonObject> Say(Home app, string message)
        {
            List<Act> acts = await app.HandleAsync(JsonObject.Parse(message));
            That(acts.Count <= 1, "one thing at a time");
            return acts.Count == 0 ? null : acts[0].Say ?? new JsonObject { ["op"] = JsonValue.CreateStringValue("go") };
        }

        private Task<JsonObject> Look(Home app, string homes, string user = "anna") =>
            Say(app, "{\"op\":\"look\",\"device\":\"Xbox Series X #1a2b\",\"pair\":" + Pair(user, 1) + ",\"at\":" + Now() + ",\"homes\":[" + homes + "]}");

        private static string OpOf(JsonObject o) => o?.GetNamedString("op");
        private static string AccessOf(JsonObject hello) => hello.GetNamedObject("pair").GetNamedString("access_token");

        /// <summary>The page has asked the main server, and moved.</summary>
        private async Task<Home> OnBox()
        {
            Home app = App();
            JsonObject ready = await Look(app, Answer());
            Is("{\"gone\":false,\"keep\":true,\"op\":\"ready\",\"ready\":true,\"type\":\"home\"}", Sorted(ready));
            Is(null, await Say(app, "{\"op\":\"tokens\",\"pair\":" + Pair("anna", 5) + ",\"at\":" + Now() + "}"));
            Is("go", OpOf(await Say(app, "{\"op\":\"move\"}")));
            Is(Slot.Box, app.Active);
            return app;
        }

        private void Aged(long ms)
        {
            SignIn s = SignIn.FromPair(JsonObject.Parse(Pair("anna", 1)), Now() - ms);
            kept.Keep(Slot.Main, s);
        }

        [Test]
        public Task The_proof_is_the_one_that_the_server_makes()
        {
            // internal/linkshare/home_test.go, TestProve.
            byte[] key = Home.Unhex("481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0");
            Is("e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9",
                Home.Proof(key, "11111111-2222-4333-8444-555555555555", "http://192.168.1.20:7070", string.Concat(Enumerable.Repeat("a1", 16))));
            Is(null, Home.Unhex("0f"));
            return Task.CompletedTask;
        }

        [Test]
        public Task Goes_only_to_addresses_in_a_home()
        {
            foreach (string a in new[] { "http://192.168.1.20:7070", "http://10.0.0.1:80", "http://172.16.0.1:7070", "http://172.31.255.1:7070", "http://[fd00::7]:7070" })
            {
                That(Home.IsHomeAddress(a), a);
            }
            foreach (string a in new[] {
                "http://203.0.113.7:7070", "https://192.168.1.20:7070", "http://172.32.0.1:7070", "http://192.168.1.20:7070/x",
                "http://192.168.1.20", "http://nas:7070", "http://127.0.0.1:7070", "http://192.168.1.20.example.net:7070",
                "http://a@192.168.1.20:7070", "http://192.168.1.20:7070?x=1", "http://3232235796:7070", "http://100.100.1.1:7070",
                "http://[2001:db8::1]:7070", "http://[::ffff:203.0.113.7]:7070", "file:///etc/passwd", "" })
            {
                That(!Home.IsHomeAddress(a), a);
            }
            return Task.CompletedTask;
        }

        [Test]
        public async Task Without_a_box_nothing_is_asked_and_the_page_keeps_its_sign_in()
        {
            Home app = App();
            await app.DecideAsync();
            Is(main.At, app.Server);
            Is("&home=1", app.PageParams());
            Is(null, await Look(app, ""));
            Is(null, kept.Read(Slot.Main));
            Is(0, main.Calls.Count + box.Calls.Count);
        }

        [Test]
        public async Task Hears_of_it_signs_in_there_without_anybody_typing_and_uses_it_from_then_on()
        {
            Home app = await OnBox();
            // The code is approved only as one of this box's.
            Seen claim = main.Last("POST /api/v1/auth/pair/claim");
            Is("access-anna-1", claim.Bearer);
            Is("{\"device_name\":\"Xbox Series X #1a2b\",\"outpost\":\"o1\",\"pin\":\"123456\"}", Sorted(claim.Body));
            Is("device", box.Last("GET /api/v1/auth/pair/poll").Bearer);
            // The list of signed-in devices there says what it is; the question
            // whether it is the box at all doesn't.
            Is("OnScreen-Xbox", box.Last("GET /api/v1/auth/pair/poll").Name);
            Is("", box.Last("GET /api/v1/outpost/hello").Name);
            // What the main server gave the app never goes to the box.
            That(box.Calls.All(c => !c.Bearer.Contains("anna") && !c.Body.Stringify().Contains("anna")), "a sign-in went to the box");
            Is(box.At, app.Server);
            Is("&home=1&known=1&signin=1&box=Cabin%20%26%20co", app.PageParams());
            // Its page gets the one for the box.
            JsonObject hello = await Say(app, "{\"op\":\"hello\"}");
            Is("access-anna-1", AccessOf(hello));
            Is(false, hello.GetNamedBoolean("out"));
            // And what it needs to ask the box for its proof, later on.
            Is("{\"at\":\"" + box.At + "\",\"key\":\"" + KEY + "\",\"person\":\"anna\"}", Sorted(hello.GetNamedObject("prove")));
            Is("access-anna-5", kept.Read(Slot.Main).Access);
            // Started again: at the box at once. Once is enough for signing in.
            box.ForgetCalls();
            app = App();
            await app.DecideAsync();
            Is(box.At, app.Server);
            Is("GET /api/v1/outpost/hello", string.Join(", ", box.Calls.Select(c => c.What)));
        }

        [Test]
        public async Task Uses_the_main_server_when_the_box_does_not_answer_and_finds_it_without_internet()
        {
            await OnBox();
            box.Key = null; // the address is somebody else's now
            Home app = App();
            await app.DecideAsync();
            Is(main.At, app.Server);
            Is("access-anna-5", AccessOf(await Say(app, "{\"op\":\"hello\"}")));
            Is(null, await Say(app, "{\"op\":\"check\"}"));
            box.Key = KEY;
            kept.MainServer = "http://127.0.0.1:1";
            JsonObject ready = await Say(app, "{\"op\":\"check\"}");
            Is("ready", OpOf(ready));
            Is(true, ready.GetNamedBoolean("ready"));
        }

        [Test]
        public async Task Does_not_wait_long_for_an_address_that_says_nothing()
        {
            var silent = new TcpListener(IPAddress.Loopback, 0);
            silent.Start();
            var b = new HomeBox { Key = KEY, Person = "anna", Addresses = { "http://" + silent.LocalEndpoint } };
            Stopwatch w = Stopwatch.StartNew();
            Is(null, await App().FindAsync(b, Home.FindWait));
            That(w.ElapsedMilliseconds < 2500, w.ElapsedMilliseconds + " ms");
        }

        [Test]
        public async Task Says_nothing_to_another_server_at_the_same_address()
        {
            box.Key = string.Concat(Enumerable.Repeat("ab", 32));
            Is(null, await Look(App(), Answer()));
            Is(null, kept.Read(Slot.Box));
            That(box.Calls.All(c => c.What == "GET /api/v1/outpost/hello"), "it said something");
            // Nor to one that sends the app on to the box.
            box.Key = KEY;
            box.ForgetCalls();
            var other = new Server();
            other.On("GET /api/v1/outpost/hello", (302, box.At + "/api/v1/outpost/hello"));
            Is(null, await Look(App(), Answer(at: other.At)));
            Is(1, other.Calls.Count);
            Is(0, box.Calls.Count);
        }

        [Test]
        public async Task Approves_nothing_that_the_box_says_the_main_server_does_not_know()
        {
            box.On("POST /api/v1/auth/pair/code", (201, "{\"pin\":\"123456\",\"device_token\":\"device\",\"on_main\":false}"));
            Is(null, await Look(App(), Answer()));
            Is(0, main.Count("POST /api/v1/auth/pair/claim"));
        }

        [Test]
        public async Task Tells_the_main_server_that_this_console_cannot_reach_the_box_and_when_it_can_again()
        {
            box.Key = null;
            Home app = App();
            await Look(app, Answer("null")); // it never leaves the home, so it says so all the same
            await Look(app, Answer("null"));
            Is(1, main.Count("POST /api/v1/outposts/o1/tried"));
            JsonObject said = main.Last("POST /api/v1/outposts/o1/tried").Body;
            string id = said.GetNamedString("device_id");
            That(id.Length == 32 && id.All(Uri.IsHexDigit), id);
            Is("{\"address\":\"http://127.0.0.1:1\",\"device\":\"Xbox Series X #1a2b\",\"device_id\":\"" + id + "\",\"reached\":false,\"stays\":true}", Sorted(said));
            box.Key = KEY;
            app = App();
            Is("ready", OpOf(await Look(app, Answer())));
            said = main.Last("POST /api/v1/outposts/o1/tried").Body;
            Is(id, said.GetNamedString("device_id"));
            Is(true, said.GetNamedBoolean("reached"));
            main.ForgetCalls();
            await Look(app, Answer());
            Is(0, main.Count("POST /api/v1/outposts/o1/tried"));
        }

        [Test]
        public async Task Does_not_look_for_it_away_from_home()
        {
            Home app = App();
            Is(null, await Look(app, Answer("false")));
            Is(0, main.Calls.Count + box.Calls.Count);
            Is("Cabin & co", app.KnownBox.Name); // for the next time at home
        }

        [Test]
        public async Task Forgets_a_box_that_is_gone_or_was_set_up_again()
        {
            Home app = await OnBox();
            string other = string.Concat(Enumerable.Repeat("cd", 32));
            main.On("GET /api/v1/outposts/home", (200, "[" + Answer(key: other) + "]"));
            List<Act> acts = await app.LookFromBoxAsync();
            Is("leave", OpOf(acts.Single().Say));
            Is(null, kept.Read(Slot.Box));
            Is("go", OpOf(await Say(app, "{\"op\":\"idle\"}")));
            Is(main.At, app.Server);
            Is("access-anna-5", AccessOf(await Say(app, "{\"op\":\"hello\"}")));
            box.Key = other; // learnt anew
            Is("ready", OpOf(await Look(app, Answer(key: other))));
            Is(null, await Look(app, "")); // gone
            Is(null, app.KnownBox);
            Is(0, kept.SignIns.Count);
        }

        [Test]
        public async Task Never_as_somebody_else()
        {
            await OnBox();
            box.Key = null;
            Home app = App();
            await app.DecideAsync();
            box.Key = KEY;
            // ben signs in on the main server: the box goes on without anna.
            await Say(app, "{\"op\":\"tokens\",\"pair\":" + Pair("ben", 1) + ",\"at\":" + Now() + "}");
            Is(null, kept.Read(Slot.Box));
            await Until(() => box.Count("POST /api/v1/auth/logout") == 1, "ending her session there");
            Is(null, await Say(app, "{\"op\":\"check\"}"));
            Is("stay", OpOf(await Say(app, "{\"op\":\"move\"}")));
        }

        [Test]
        public async Task Drops_a_sign_in_on_the_box_that_came_too_late()
        {
            box.On("GET /api/v1/auth/pair/poll", (202, "null"));
            Home app = App();
            Task<JsonObject> look = Look(app, Answer());
            await Until(() => main.Count("POST /api/v1/auth/pair/claim") == 1, "the claim");
            await Say(app, "{\"op\":\"signedOut\",\"rejected\":false}");
            box.On("GET /api/v1/auth/pair/poll", (200, Pair("anna", 1)));
            Is(null, await look);
            Is(0, kept.SignIns.Count);
            Is("refresh-anna-1", box.Last("POST /api/v1/auth/logout").Body.GetNamedString("refresh_token"));
        }

        [Test]
        public async Task When_only_the_box_refuses_the_sign_in_the_other_one_stays()
        {
            Home app = await OnBox();
            Is("go", OpOf(await Say(app, "{\"op\":\"signedOut\",\"rejected\":true}")));
            Is(main.At, app.Server);
            JsonObject hello = await Say(app, "{\"op\":\"hello\"}");
            Is("access-anna-5", AccessOf(hello));
            Is(false, hello.GetNamedBoolean("out"));
            // No second try in this run: the two could go back and forth for good.
            Is(null, await Look(app, Answer()));
            Is("ready", OpOf(await Look(App(), Answer())));
        }

        [Test]
        public async Task Renews_the_main_servers_sign_in_while_the_box_is_used()
        {
            Home app = await OnBox();
            main.ForgetCalls();
            Is(0, (await app.LookFromBoxAsync()).Count);
            Is(1, main.Count("GET /api/v1/outposts/home"));
            Aged(5 * Hour); // run out, but the renewal isn't due
            await app.LookFromBoxAsync();
            Is(0, main.Count("POST /api/v1/auth/refresh"));
            Aged(72 * Hour);
            await app.LookFromBoxAsync();
            Is("refresh-anna-1", main.Last("POST /api/v1/auth/refresh").Body.GetNamedString("refresh_token"));
            Is("OnScreen-Xbox", main.Last("POST /api/v1/auth/refresh").Name);
            Is("access-anna-2", main.Last("GET /api/v1/outposts/home").Bearer);
            Is("refresh-anna-2", kept.Read(Slot.Main).Refresh);
            foreach (int status in new[] { 500, 503, 429 })
            {
                Aged(72 * Hour);
                main.On("POST /api/v1/auth/refresh", (status, "null"));
                Is(0, (await app.LookFromBoxAsync()).Count);
                Is("refresh-anna-1", kept.Read(Slot.Main).Refresh);
            }
        }

        [Test]
        public async Task Signed_out_when_the_main_server_refuses_the_sign_in()
        {
            Home app = await OnBox();
            Aged(72 * Hour);
            main.On("POST /api/v1/auth/refresh", (401, "null"));
            Is("leave", OpOf((await app.LookFromBoxAsync()).Single().Say));
            // The page goes on until nothing plays; what it says about its
            // tokens meanwhile doesn't sign anybody in again.
            await Say(app, "{\"op\":\"tokens\",\"pair\":" + Pair("anna", 7) + ",\"at\":" + Now() + "}");
            Is(0, kept.SignIns.Count);
            await Say(app, "{\"op\":\"idle\"}");
            Is("&home=1&known=1&signin=1", app.PageParams());
            Is(true, (await Say(app, "{\"op\":\"hello\"}")).GetNamedBoolean("out"));
            Is(false, (await Say(app, "{\"op\":\"hello\"}")).GetNamedBoolean("out")); // once
        }

        /// <summary>A proxy in front of a main server that is down answers for
        /// it, and just then the box is needed.</summary>
        [Test]
        public async Task Only_the_main_server_itself_says_that_there_is_no_box()
        {
            Home app = await OnBox();
            foreach ((int, string) answer in new[] { (404, Server.Page), (200, Server.Page), (200, "{}"), (200, "[{\"id\":\"o1\"}]"), (502, Server.Page), (500, "null") })
            {
                main.On("GET /api/v1/outposts/home", answer);
                Is(0, (await app.LookFromBoxAsync()).Count);
                That(app.KnownBox != null && kept.Read(Slot.Box) != null, answer + " made it forget the box");
            }
            // Nor that the sign-in is over.
            foreach ((int, string) answer in new[] { (401, Server.Page), (403, Server.Page), (200, Server.Page) })
            {
                Aged(72 * Hour);
                main.On("POST /api/v1/auth/refresh", answer);
                Is(0, (await app.LookFromBoxAsync()).Count);
                Is("refresh-anna-1", kept.Read(Slot.Main).Refresh);
            }
            // It is back, and an older version now: that is an answer.
            Aged(0);
            main.On("GET /api/v1/outposts/home", (404, "\"not found\""));
            Is("leave", OpOf((await app.LookFromBoxAsync()).Single().Say));
            Is(null, app.KnownBox);
        }

        [Test]
        public async Task A_full_disk_breaks_nothing()
        {
            kept.Full = true;
            Home app = App();
            for (int i = 0; i < 2; i++)
            {
                Is(null, await Look(app, Answer()));
                Is(null, await Say(app, "{\"op\":\"check\"}"));
            }
            await app.DecideAsync();
            Is(main.At, app.Server);
        }

        [Test]
        public async Task Nor_does_a_message_that_is_none()
        {
            Home app = App();
            foreach (string m in new[] { "{}", "{\"op\":1}", "{\"op\":\"look\"}", "{\"op\":\"look\",\"pair\":[],\"homes\":{}}", "{\"op\":\"tokens\",\"pair\":7,\"at\":\"x\"}" })
            {
                Is(null, await Say(app, m));
            }
        }

        [Test]
        public async Task Never_two_uses_of_one_refresh_token()
        {
            Home app = await OnBox();
            Aged(72 * Hour);
            main.ForgetCalls();
            // The page goes back while the renewal is on its way.
            Task<List<Act>> look = app.LookFromBoxAsync();
            await Until(() => main.Count("POST /api/v1/auth/refresh") == 1, "the renewal");
            await Say(app, "{\"op\":\"idle\"}");
            Is("refresh-anna-2", kept.Read(Slot.Main).Refresh);
            await look;
            // From here on the page renews it, and nobody else.
            Aged(72 * Hour);
            await app.LookFromBoxAsync();
            Is(1, main.Count("POST /api/v1/auth/refresh"));
        }

        [Test]
        public async Task Signs_out_on_both()
        {
            Home app = await OnBox();
            Is("go", OpOf(await Say(app, "{\"op\":\"signedOut\",\"rejected\":false}")));
            await Until(() => main.Count("POST /api/v1/auth/logout") == 1, "ending the main server's session");
            Is("refresh-anna-5", main.Last("POST /api/v1/auth/logout").Body.GetNamedString("refresh_token"));
            Is(0, kept.SignIns.Count);
            // The main server's page has the old one in its own storage.
            Is(true, (await Say(app, "{\"op\":\"hello\"}")).GetNamedBoolean("out"));

            // On the main server's page, the box has to prove itself before it is told.
            await OnBox();
            box.Key = null;
            app = App();
            await app.DecideAsync();
            box.Key = KEY;
            box.ForgetCalls();
            Is(null, await Say(app, "{\"op\":\"signedOut\",\"rejected\":false}"));
            await Until(() => box.Count("POST /api/v1/auth/logout") == 1, "ending the box's session");
            Is("GET /api/v1/outpost/hello", box.Calls[0].What);
        }

        [Test]
        public async Task Says_so_when_a_sign_in_could_not_be_removed()
        {
            Home app = await OnBox();
            kept.Stuck = true;
            await Say(app, "{\"op\":\"signedOut\",\"rejected\":false}");
            Is(true, app.NotRemoved);
            kept.Stuck = false;
            app.ForgetServer();
            Is(false, app.NotRemoved);
        }

        [Test]
        public async Task Stays_on_the_box_when_the_main_server_is_not_there_either()
        {
            Home app = await OnBox();
            box.Key = null;
            main.On(Capabilities, (502, "null"));
            Is(null, await Say(app, "{\"op\":\"check\"}"));
            main.On(Capabilities, (200, ItsOwn));
            Is("leave", OpOf(await Say(app, "{\"op\":\"check\"}")));
        }

        /// <summary>Where the box was when its plug was pulled: something that
        /// still takes the connection and never answers, and an address where
        /// nothing does.</summary>
        [Test]
        public async Task A_box_that_vanished_is_noticed_soon()
        {
            Home app = await OnBox();
            var silent = new TcpListener(IPAddress.Loopback, 0);
            silent.Start();
            foreach (string at in new[] { "http://" + silent.LocalEndpoint, "http://10.255.255.1:7070" })
            {
                kept.SetNote("box", "{\"id\":\"o1\",\"name\":\"Cabin\",\"key\":\"" + KEY + "\",\"person\":\"anna\",\"addresses\":[\"" + at + "\"]}");
                Stopwatch w = Stopwatch.StartNew();
                // Several requests of the page wait for it: one of them looks.
                JsonObject[] said = await Task.WhenAll(Enumerable.Range(0, 4).Select(_ => Say(app, "{\"op\":\"check\",\"look\":false}")));
                Is("leave", string.Join(",", said.Where(s => s != null).Select(OpOf)));
                That(said.Single(s => s != null).GetNamedBoolean("gone"), "because it gives no answer");
                That(w.ElapsedMilliseconds < 3500, at + ": " + w.ElapsedMilliseconds + " ms");
            }
        }

        /// <summary>Two films at once and a scan: its answer takes longer than
        /// the app would wait for it at the start.</summary>
        [Test]
        public async Task A_box_that_is_only_busy_is_not_left()
        {
            Home app = await OnBox();
            box.SlowMs = 2000;
            Is(null, await Say(app, "{\"op\":\"check\"}"));
            // The start doesn't wait so long.
            app = App();
            await app.DecideAsync();
            Is(main.At, app.Server);
        }

        [Test]
        public async Task A_box_without_a_TV_app_is_none()
        {
            tvApp = false;
            Home app = App();
            Is(false, (await Look(app, Answer())).GetNamedBoolean("ready"));
            await app.DecideAsync();
            Is(Slot.Main, app.Active);
        }

        [Test]
        public async Task Leaves_a_box_alone_whose_page_says_nothing()
        {
            Home app = await OnBox();
            That((await app.UnusableAsync()).Single().Go, "back to the main server");
            Is(main.At, app.Server);
            Is(null, await Say(app, "{\"op\":\"check\"}"));
        }

        // ── Leaving, and without internet ───────────────────────────────────

        /// <summary>"Forget server": the page signs out, and asks for the
        /// server prompt next.</summary>
        [Test]
        public async Task A_page_that_changes_the_server_is_not_replaced_before()
        {
            Home app = await OnBox();
            Is(null, await Say(app, "{\"op\":\"signedOut\",\"rejected\":false,\"leaving\":true}"));
            Is(Slot.Box, app.Active); // it is still the page that is listened to
            Is(0, kept.SignIns.Count);
            app.ForgetServer();
            Is(null, app.KnownBox);
            // The main server's page, which wasn't there, has to be told. When it
            // was itself, the next server's page has nothing to hear.
            That(kept.Note("signed_out") != null, "the main server's page");
            app = App();
            await Say(app, "{\"op\":\"signedOut\",\"rejected\":false,\"leaving\":true}");
            app.ForgetServer();
            Is("&home=1", app.PageParams());
        }

        /// <summary>The user pressed "Sign out" just when the shell opened the
        /// other page.</summary>
        [Test]
        public async Task A_page_that_was_just_replaced_signs_out_on_both()
        {
            Home app = await OnBox();
            app.SignedOutLate();
            await Until(() => box.Count("POST /api/v1/auth/logout") == 1, "ending the box's session");
            Is(0, kept.SignIns.Count);
            Is(true, (await Say(app, "{\"op\":\"hello\"}")).GetNamedBoolean("out"));
        }

        private void MainIsOff() => main.On(Capabilities, (502, Server.Page));

        [Test]
        public async Task People_sign_in_on_the_box_without_internet()
        {
            Home app = await OnBox();
            MainIsOff();
            Is("login", OpOf(await Say(app, "{\"op\":\"signedOut\",\"rejected\":false}")));
            // The same after a restart. What the page has in its own storage is over.
            app = App();
            await app.DecideAsync();
            Is(box.At, app.Server);
            That(app.PageParams().Contains("&signin=1&box="), app.PageParams());
            JsonObject hello = await Say(app, "{\"op\":\"hello\"}");
            Is(true, hello.GetNamedBoolean("out"));
            That(!hello.ContainsKey("pair") && hello.ContainsKey("prove"), "somebody's sign-in");
            // anna's page of the main server isn't ben's later on.
            await Say(app, "{\"op\":\"tokens\",\"pair\":" + Pair("ben", 1) + ",\"at\":" + Now() + "}");
            app = App();
            await app.DecideAsync();
            Is("access-ben-1", AccessOf(await Say(app, "{\"op\":\"hello\"}")));
            // The internet is back, and ben is still here.
            main.On(Capabilities, (200, ItsOwn));
            Is(null, await Say(app, "{\"op\":\"check\",\"silent\":true}"));
            box.Key = null;
            await app.DecideAsync();
            Is(main.At, app.Server);
            Is(true, (await Say(app, "{\"op\":\"hello\"}")).GetNamedBoolean("out"));
        }

        [Test]
        public async Task Nobody_signed_in_on_the_box_goes_back_when_the_main_server_answers()
        {
            Home app = await OnBox();
            MainIsOff();
            await Say(app, "{\"op\":\"signedOut\",\"rejected\":false}");
            Is(null, await Say(app, "{\"op\":\"check\"}"));
            main.On(Capabilities, (200, ItsOwn));
            Is("leave", OpOf(await Say(app, "{\"op\":\"check\"}")));
            Is("go", OpOf(await Say(app, "{\"op\":\"idle\"}")));
            Is(main.At, app.Server);
            // And from its sign-in screen to the box when it is gone again.
            MainIsOff();
            Is("{\"gone\":true,\"keep\":false,\"op\":\"ready\",\"ready\":true,\"type\":\"home\"}", Sorted(await Say(app, "{\"op\":\"check\",\"silent\":true}")));
            Is("go", OpOf(await Say(app, "{\"op\":\"move\"}")));
            Is(box.At, app.Server);
        }

        // ── A main server that only the web view can tell anything about ─────

        /// <summary>The box is known, nobody is signed in on it, and the main
        /// server is each of these in turn. It may be there for the web view or
        /// not: something that turns away whatever isn't a browser looks the same
        /// from here as a router that answers for everybody while the internet is
        /// down.</summary>
        private IEnumerable<string> Unclear()
        {
            kept.SetNote("box", "{\"id\":\"o1\",\"name\":\"Cabin\",\"key\":\"" + KEY + "\",\"person\":\"anna\",\"addresses\":[\"" + box.At + "\"]}");
            foreach (var (what, status, data) in new[]
            {
                ("https with a certificate that isn't trusted", 0, ""), ("403 for whatever isn't a browser", 403, Server.Page),
                ("a router's page", 200, Server.Page), ("a router's redirect", 302, "http://192.168.1.1/"), ("another service", 200, "{\"hello\":1}"),
            })
            {
                var server = new Server(https: status == 0);
                server.On(Capabilities, status == 0 ? (200, ItsOwn) : (status, data));
                kept.MainServer = server.At;
                kept.SignIns.Clear();
                box.Key = KEY;
                yield return what;
            }
        }

        [Test]
        public async Task Tells_an_answer_of_the_main_server_from_somebody_elses()
        {
            Is(MainServer.There, await App().MainStateAsync());
            foreach (int status in new[] { 502, 503, 504 })
            {
                main.On(Capabilities, (status, Server.Page));
                Is(MainServer.Gone, await App().MainStateAsync());
            }
            var silent = new TcpListener(IPAddress.Loopback, 0);
            silent.Start();
            foreach (string at in new[] { "http://127.0.0.1:1", "http://onscreen.invalid", "http://" + silent.LocalEndpoint })
            {
                kept.MainServer = at;
                That(await App().MainStateAsync() == MainServer.Gone, at);
            }
            foreach (string what in Unclear()) That(await App().MainStateAsync() == MainServer.Unclear, what);
        }

        [Test]
        public async Task A_main_server_that_only_its_page_can_tell_anything_about_is_opened()
        {
            foreach (string what in Unclear())
            {
                Home app = App();
                await app.DecideAsync();
                That(app.Active == Slot.Main && app.Unsure, what + ": at the start");
                That(app.PageParams().Contains("&signin=1"), "its page has to say hello");
                // It is there: nothing is wrong with it.
                app.MainIsHeard();
                Is(null, await Say(app, "{\"op\":\"check\",\"silent\":true,\"heard\":true}"));
                Is(null, await Say(app, "{\"op\":\"check\",\"silent\":false}"));
                // It isn't, asked twice: from its page while running, or at the start.
                Is(true, (await Say(app, "{\"op\":\"check\",\"silent\":true,\"heard\":false}")).GetNamedBoolean("gone"));
                await app.DecideAsync(withoutMain: true);
                That(app.Active == Slot.Box, what + ": without it");
            }
        }

        [Test]
        public async Task There_is_a_way_back_from_the_box_to_a_main_server_that_may_be_there()
        {
            const string check = "{\"op\":\"check\",\"silent\":false}";
            foreach (string what in Unclear())
            {
                Home app = App();
                await app.DecideAsync(withoutMain: true);
                Is(null, await Say(app, check)); // not at once
                await Task.Delay(120);
                That(OpOf(await Say(app, check)) == "leave", what);
                Is("go", OpOf(await Say(app, "{\"op\":\"idle\"}")));
                That(app.Active == Slot.Main && app.Unsure, what + ": its page finds out");
                await app.DecideAsync(withoutMain: true);
                await Task.Delay(120);
                Is(null, await Say(app, check)); // less often each time
                await Task.Delay(120);
                Is("leave", OpOf(await Say(app, check)));
                // Signed in on the box, and that gives no answer any more.
                app = App();
                kept.Keep(Slot.Box, SignIn.FromPair(JsonObject.Parse(Pair("anna", 1)), Now()));
                await app.DecideAsync();
                Is(Slot.Box, app.Active);
                box.Key = null;
                That(OpOf(await Say(app, "{\"op\":\"check\",\"silent\":true}")) == "leave", what + ": when the box is gone");
            }
        }

        [Test]
        public async Task Says_whether_the_main_server_is_there_before_somebody_signs_out()
        {
            Home app = await OnBox();
            Is(true, (await Say(app, "{\"op\":\"main\"}")).GetNamedBoolean("there"));
            MainIsOff();
            Is(false, (await Say(app, "{\"op\":\"main\"}")).GetNamedBoolean("there"));
        }

        /// <summary>Two films at once: its proof takes too long, and there is no
        /// internet.</summary>
        [Test]
        public async Task A_busy_box_is_not_left_for_a_main_server_that_is_not_there()
        {
            foreach (bool onlyThere in new[] { false, true })
            {
                box.Key = KEY;
                main.On(Capabilities, (200, ItsOwn));
                kept.SignIns.Clear();
                Home app = await OnBox();
                if (onlyThere) kept.Keep(Slot.Main, null);
                box.Key = null;
                MainIsOff();
                Is(null, await Say(app, "{\"op\":\"check\",\"silent\":true}"));
                // With the main server there, that is the place to go to.
                main.On(Capabilities, (200, ItsOwn));
                Is("leave", OpOf(await Say(app, "{\"op\":\"check\",\"silent\":true}")));
            }
        }

        /// <summary>One request that failed says little.</summary>
        [Test]
        public async Task Has_a_second_look_before_it_leaves_the_main_server()
        {
            await OnBox();
            box.Key = null;
            Home app = App();
            await app.DecideAsync();
            box.Key = KEY;
            Is(false, (await Say(app, "{\"op\":\"check\",\"silent\":true}")).GetNamedBoolean("gone"));
            MainIsOff();
            Is(false, (await Say(app, "{\"op\":\"check\",\"silent\":false}")).GetNamedBoolean("gone"));
            Is(true, (await Say(app, "{\"op\":\"check\",\"silent\":true}")).GetNamedBoolean("gone"));
        }

        [Test]
        public async Task Stays_at_the_address_that_works()
        {
            Home app = await OnBox();
            var other = new Server { Key = KEY };
            kept.SetNote("box", "{\"id\":\"o1\",\"name\":\"Cabin\",\"key\":\"" + KEY + "\",\"person\":\"anna\",\"addresses\":[\"" + other.At + "\",\"" + box.At + "\"]}");
            box.SlowMs = 400; // the one in use is the slower one now
            for (int i = 0; i < 5; i++) Is(null, await Say(app, "{\"op\":\"check\",\"silent\":true}"));
            box.Key = null;
            Is("ready", OpOf(await Say(app, "{\"op\":\"check\",\"silent\":true}")));
            Is("go", OpOf(await Say(app, "{\"op\":\"move\"}")));
            Is(other.At, app.Server);
        }

        // ── Renewals whose answer is lost ───────────────────────────────────

        private const string Refresh = "POST /api/v1/auth/refresh";

        private void Due()
        {
            Aged(72 * Hour);
            main.ForgetCalls();
        }

        [Test]
        public async Task Tries_a_renewal_again_at_once_when_its_answer_is_lost()
        {
            // The request never got through: the second try works.
            Home app = await OnBox();
            Due();
            main.On(Refresh, (Server.Lost, ""), (200, Pair("anna", 2)));
            await app.LookFromBoxAsync();
            Is("refresh-anna-2", kept.Read(Slot.Main).Refresh);
            Is(null, kept.Note("renewing"));
            // It did, and the server refuses the old token now. That is over on
            // this console. The box isn't, and nor is any other device.
            Due();
            main.On(Refresh, (Server.Lost, ""), (401, "null"));
            Is(0, (await app.LookFromBoxAsync()).Count);
            Is(2, main.Count(Refresh));
            Is(null, kept.Read(Slot.Main));
            That(kept.Read(Slot.Box) != null, "still signed in on the box");
            // Its page has the old one too, and is told.
            await Say(app, "{\"op\":\"idle\"}");
            Is(true, (await Say(app, "{\"op\":\"hello\"}")).GetNamedBoolean("out"));
        }

        /// <summary>A proxy in front of the server gave up on it. That says
        /// nothing about what the server did with the token.</summary>
        [Test]
        public async Task A_proxys_error_on_a_renewal_is_no_answer()
        {
            Home app = await OnBox();
            foreach (int status in new[] { 502, 503, 504 })
            {
                Due();
                kept.SetNote("renewing", null);
                main.On(Refresh, (status, Server.Page), (401, "null"));
                Is(0, (await app.LookFromBoxAsync()).Count);
                Is(2, main.Count(Refresh)); // again at once
                Is(null, kept.Read(Slot.Main)); // it had been renewed
                That(kept.Read(Slot.Box) != null, "over on this console alone");
            }
            // The server's own 503: it couldn't look the token up, and hasn't used it.
            Due();
            main.On(Refresh, (503, "null"));
            await app.LookFromBoxAsync();
            Is(1, main.Count(Refresh));
            That(kept.Read(Slot.Main) != null && kept.Note("renewing") == null, "it is still good");
        }

        [Test]
        public async Task Does_not_use_the_old_token_hours_later()
        {
            Home app = await OnBox();
            Due();
            main.On(Refresh, (Server.Lost, ""));
            await app.LookFromBoxAsync();
            Is(4, main.Count(Refresh));
            main.On(Refresh, (200, Pair("anna", 2)));
            app = App(); // soon after, it may ask once more
            await app.DecideAsync();
            That(kept.Read(Slot.Main) != null, "it was dropped too soon");
            kept.SetNote("renewing", (Now() - 3 * Hour).ToString());
            app = App();
            await app.DecideAsync();
            Is(Slot.Box, app.Active);
            await app.LookFromBoxAsync();
            Is(4, main.Count(Refresh));
            Is(null, kept.Read(Slot.Main));
            // Nor does the page get such a one.
            Due();
            kept.SetNote("renewing", Now().ToString());
            await Say(app, "{\"op\":\"idle\"}");
            JsonObject hello = await Say(app, "{\"op\":\"hello\"}");
            That(!hello.ContainsKey("pair") && hello.GetNamedBoolean("out"), "the page got it");
        }

        [Test]
        public async Task A_renewal_that_was_never_sent_is_no_reason_to_doubt()
        {
            Home app = await OnBox();
            Due();
            MainIsOff();
            await app.LookFromBoxAsync();
            Is(0, main.Count(Refresh));
            kept.MainServer = "http://127.0.0.1:1";
            await app.LookFromBoxAsync();
            That(kept.Read(Slot.Main) != null && kept.Note("renewing") == null, "it was dropped");
        }

        [Test]
        public async Task Renews_nothing_while_it_is_suspended_and_waits_for_what_is_under_way()
        {
            Home app = await OnBox();
            Due();
            main.SlowMs = 300;
            Task<List<Act>> look = app.LookFromBoxAsync();
            await Until(() => kept.Note("renewing") != null, "the renewal");
            await app.CloseAsync();
            Is("refresh-anna-2", kept.Read(Slot.Main).Refresh);
            await look;
            main.SlowMs = 0;
            Due();
            await app.LookFromBoxAsync();
            Is(0, main.Count(Refresh));
            app.Resume();
            await app.LookFromBoxAsync();
            Is(1, main.Count(Refresh));
        }

        [Test]
        public async Task A_sign_out_during_a_renewal_counts()
        {
            Home app = await OnBox();
            Due();
            main.SlowMs = 300;
            Task<List<Act>> look = app.LookFromBoxAsync();
            await Until(() => kept.Note("renewing") != null, "the renewal");
            await Say(app, "{\"op\":\"signedOut\",\"rejected\":false}");
            await look;
            Is(0, kept.SignIns.Count);
            Is(null, kept.Note("renewing"));
            await Until(() => main.Calls.Any(c => c.What == "POST /api/v1/auth/logout" && c.Body.GetNamedString("refresh_token") == "refresh-anna-2"), "ending the new one");
        }

        // ── Helpers ─────────────────────────────────────────────────────────

        private static async Task Until(Func<bool> f, string what)
        {
            for (int i = 0; !f(); i++)
            {
                That(i < 1000, what + " didn't happen");
                await Task.Delay(5);
            }
        }

        private static string Sorted(JsonObject o)
        {
            return "{" + string.Join(",", o.Keys.OrderBy(k => k, StringComparer.Ordinal).Select(k => "\"" + k + "\":" + o[k].Stringify())) + "}";
        }

        private static void That(bool ok, string what)
        {
            if (!ok) throw new Exception(what);
        }

        private static void Is(object want, object got)
        {
            if (!Equals(want, got)) throw new Exception("want " + (want ?? "nothing") + ", got " + (got ?? "nothing"));
        }
    }
}
