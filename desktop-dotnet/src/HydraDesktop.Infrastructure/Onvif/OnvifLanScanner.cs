using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Text;
using System.Text.RegularExpressions;
using HydraDesktop.Domain;

namespace HydraDesktop.Infrastructure.Onvif;

public static class OnvifLanScanner
{
    private static readonly HttpClient Http = new() { Timeout = TimeSpan.FromSeconds(4) };

    private const string WsProbe = """
        <?xml version="1.0" encoding="UTF-8"?>
        <e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope" xmlns:w="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" xmlns:dn="http://www.onvif.org/ver10/network/wsdl">
          <e:Header>
            <w:MessageID>uuid:84ede3de-7dec-11d0-c360-f01234567890</w:MessageID>
            <w:To e:mustUnderstand="true">urn:schemas-xmlsoap-org:ws:2005:04:discovery</w:To>
            <w:Action a:mustUnderstand="true" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing">http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</w:Action>
          </e:Header>
          <e:Body><d:Probe><d:Types>dn:NetworkVideoTransmitter</d:Types></d:Probe></e:Body>
        </e:Envelope>
        """;

    public static async Task<IReadOnlyList<OnvifDeviceCandidate>> ScanLanAsync(CancellationToken ct)
    {
        var list = new List<OnvifDeviceCandidate>();
        var seen = new HashSet<string>(StringComparer.OrdinalIgnoreCase);

        using var udp = new UdpClient();
        udp.EnableBroadcast = true;
        var bytes = Encoding.UTF8.GetBytes(WsProbe);
        await udp.SendAsync(bytes, bytes.Length, new IPEndPoint(IPAddress.Parse("239.255.255.250"), 3702));

        var deadline = DateTime.UtcNow.AddSeconds(2);
        while (DateTime.UtcNow < deadline && !ct.IsCancellationRequested)
        {
            using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
            cts.CancelAfter(350);
            try
            {
                var res = await udp.ReceiveAsync(cts.Token);
                var ip = res.RemoteEndPoint.Address.ToString();
                if (!seen.Add(ip)) continue;
                var xml = Encoding.UTF8.GetString(res.Buffer);
                var xaddr = ExtractXmlTag(xml, "XAddrs")?.Split(' ', StringSplitOptions.RemoveEmptyEntries).FirstOrDefault()
                            ?? $"http://{ip}/onvif/device_service";
                list.Add(new OnvifDeviceCandidate(ip, $"ONVIF Camera ({ip})", "ONVIF", xaddr, string.Empty, string.Empty));
            }
            catch { }
        }

        if (list.Count == 0 && IsWsl())
            return await ScanViaWindowsHostAsync(ct);

        return list;
    }

    public static async Task<OnvifDeviceCandidate> ProbeAsync(string ipOrXAddr, string user, string pass, CancellationToken ct)
    {
        var trimmed = ipOrXAddr.Trim();
        var deviceUrl = trimmed.StartsWith("http", StringComparison.OrdinalIgnoreCase)
            ? trimmed
            : $"http://{trimmed}/onvif/device_service";

        var mediaUrl = await ResolveMediaXAddrAsync(deviceUrl, user, pass, ct) ?? deviceUrl;
        string? profilesXml = null;
        var activeUrl = mediaUrl;
        string lastErr = "Falha ao consultar perfis ONVIF.";

        foreach (var candidate in new[]
        {
            mediaUrl,
            deviceUrl.Replace("/onvif/device_service", "/onvif/service"),
            deviceUrl.Replace("/onvif/device_service", "/onvif/media_service")
        }.Distinct())
        {
            try
            {
                profilesXml = await PostSoapAsync(candidate, BuildGetProfiles(user, pass), ct);
                activeUrl = candidate;
                break;
            }
            catch (Exception ex) { lastErr = ex.Message; }
        }

        if (string.IsNullOrEmpty(profilesXml))
            throw new InvalidOperationException(lastErr);

        var tokens = Regex.Matches(profilesXml, "token=\"([^\"]+)\"").Select(m => m.Groups[1].Value).Distinct().ToList();
        if (tokens.Count == 0)
            throw new InvalidOperationException("Nenhum perfil ONVIF retornado.");

        var mainUri = InjectCreds(await FetchUriAsync(activeUrl, tokens[0], user, pass, ct) ?? string.Empty, user, pass);
        var subUri = tokens.Count > 1
            ? InjectCreds(await FetchUriAsync(activeUrl, tokens[1], user, pass, ct) ?? string.Empty, user, pass)
            : string.Empty;

        return new OnvifDeviceCandidate(trimmed, $"ONVIF ({trimmed})", "ONVIF", activeUrl, mainUri, subUri);
    }

    private static async Task<string?> ResolveMediaXAddrAsync(string deviceUrl, string user, string pass, CancellationToken ct)
    {
        var xml = $"""
            <?xml version="1.0" encoding="utf-8"?>
            <s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl">
              {OnvifWsSecurity.BuildHeader(user, pass)}
              <s:Body><tds:GetCapabilities><tds:Category>Media</tds:Category></tds:GetCapabilities></s:Body>
            </s:Envelope>
            """;
        try
        {
            var resp = await PostSoapAsync(deviceUrl, xml, ct);
            var idx = resp.IndexOf("Media", StringComparison.OrdinalIgnoreCase);
            return idx >= 0 ? ExtractXmlTag(resp[idx..], "XAddr") : null;
        }
        catch { return null; }
    }

    private static async Task<string?> FetchUriAsync(string mediaUrl, string token, string user, string pass, CancellationToken ct)
    {
        var xml = $"""
            <?xml version="1.0" encoding="utf-8"?>
            <s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:trt="http://www.onvif.org/ver10/media/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema">
              {OnvifWsSecurity.BuildHeader(user, pass)}
              <s:Body><trt:GetStreamUri><trt:StreamSetup><tt:Stream>RTP-Unicast</tt:Stream><tt:Transport><tt:Protocol>RTSP</tt:Protocol></tt:Transport></trt:StreamSetup><trt:ProfileToken>{token}</trt:ProfileToken></trt:GetStreamUri></s:Body>
            </s:Envelope>
            """;
        var resp = await PostSoapAsync(mediaUrl, xml, ct);
        return ExtractXmlTag(resp, "Uri");
    }

    private static string BuildGetProfiles(string user, string pass) => $"""
        <?xml version="1.0" encoding="utf-8"?>
        <s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:trt="http://www.onvif.org/ver10/media/wsdl">
          {OnvifWsSecurity.BuildHeader(user, pass)}
          <s:Body><trt:GetProfiles/></s:Body>
        </s:Envelope>
        """;

    private static async Task<string> PostSoapAsync(string url, string soap, CancellationToken ct)
    {
        using var content = new StringContent(soap, Encoding.UTF8, "application/soap+xml");
        using var resp = await Http.PostAsync(url, content, ct);
        resp.EnsureSuccessStatusCode();
        return await resp.Content.ReadAsStringAsync(ct);
    }

    private static string InjectCreds(string url, string user, string pass)
    {
        if (string.IsNullOrWhiteSpace(user) || url.Contains('@')) return url;
        if (url.StartsWith("rtsp://", StringComparison.OrdinalIgnoreCase)) return $"rtsp://{user}:{pass}@{url[7..]}";
        if (url.StartsWith("rtsps://", StringComparison.OrdinalIgnoreCase)) return $"rtsps://{user}:{pass}@{url[8..]}";
        return url;
    }

    private static string? ExtractXmlTag(string xml, string tag)
    {
        var m = Regex.Match(xml, $"(?:<|<[a-zA-Z0-9]+:){tag}[^>]*>([^<]+)<", RegexOptions.IgnoreCase);
        return m.Success ? m.Groups[1].Value.Trim() : null;
    }

    private static bool IsWsl() =>
        OperatingSystem.IsLinux() && File.Exists("/proc/version") &&
        File.ReadAllText("/proc/version").Contains("microsoft", StringComparison.OrdinalIgnoreCase);

    private static async Task<IReadOnlyList<OnvifDeviceCandidate>> ScanViaWindowsHostAsync(CancellationToken ct)
    {
        const string ps = """
            $probe = '<?xml version="1.0" encoding="UTF-8"?><e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope" xmlns:w="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" xmlns:dn="http://www.onvif.org/ver10/network/wsdl"><e:Header><w:MessageID>uuid:84ede3de-7dec-11d0-c360-f01234567890</w:MessageID><w:To e:mustUnderstand="true">urn:schemas-xmlsoap-org:ws:2005:04:discovery</w:To><w:Action a:mustUnderstand="true" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing">http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</w:Action></e:Header><e:Body><d:Probe><d:Types>dn:NetworkVideoTransmitter</d:Types></d:Probe></e:Body></e:Envelope>'
            $udp = New-Object System.Net.Sockets.UdpClient; $udp.Client.ReceiveTimeout = 400
            $bytes = [Text.Encoding]::UTF8.GetBytes($probe)
            [void]$udp.Send($bytes, $bytes.Length, (New-Object System.Net.IPEndPoint([Net.IPAddress]::Parse('239.255.255.250'), 3702)))
            $end = (Get-Date).AddSeconds(2); $seen = @{}
            while ((Get-Date) -lt $end) { try { $r = New-Object System.Net.IPEndPoint([Net.IPAddress]::Any, 0); $b = $udp.Receive([ref]$r); $ip = $r.Address.ToString(); if (-not $seen.ContainsKey($ip)) { $seen[$ip] = $true; $x = [Text.Encoding]::UTF8.GetString($b); $xa = ''; if ($x -match 'XAddrs[^>]*>([^<]+)<') { $xa = ($matches[1].Trim() -split '\s+')[0] }; Write-Output "$ip|$xa" } } catch {} }
            $udp.Close()
            """;
        var psi = new ProcessStartInfo("powershell.exe", $"-NoProfile -Command \"{ps.Replace("\"", "\\\"")}\"")
        {
            RedirectStandardOutput = true,
            UseShellExecute = false
        };
        using var proc = Process.Start(psi);
        if (proc is null) return [];
        var output = await proc.StandardOutput.ReadToEndAsync(ct);
        await proc.WaitForExitAsync(ct);

        return output.Split('\n', StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries)
            .Select(line => line.Split('|', 2))
            .Where(p => p.Length >= 1 && !string.IsNullOrWhiteSpace(p[0]))
            .Select(p => new OnvifDeviceCandidate(p[0], $"ONVIF Camera ({p[0]})", "ONVIF (LAN)", p.Length > 1 && !string.IsNullOrWhiteSpace(p[1]) ? p[1] : $"http://{p[0]}/onvif/device_service", string.Empty, string.Empty))
            .ToList();
    }
}
