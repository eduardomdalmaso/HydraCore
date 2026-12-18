namespace HydraDesktop.Domain;

public enum StreamProtocol
{
    Rtsp,
    Rtmp,
    Onvif
}

public static class StreamProtocolRules
{
    public static string NormalizeStreamId(string? raw)
    {
        var id = (raw ?? string.Empty).Trim().Replace(' ', '_');
        if (id.Length is < 1 or > 64)
            throw new ArgumentException("stream_id deve ter entre 1 e 64 caracteres.");

        foreach (var ch in id)
        {
            if (!char.IsAsciiLetterOrDigit(ch) && ch != '_')
                throw new ArgumentException("stream_id aceita apenas letras, numeros e '_'.");
        }
        return id;
    }

    public static string ValidateStreamUrl(string? raw, bool allowEmpty)
    {
        var url = (raw ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(url))
            return allowEmpty ? string.Empty : throw new ArgumentException("URL do stream obrigatoria.");

        if (!url.StartsWith("rtsp://", StringComparison.OrdinalIgnoreCase) &&
            !url.StartsWith("rtsps://", StringComparison.OrdinalIgnoreCase) &&
            !url.StartsWith("rtmp://", StringComparison.OrdinalIgnoreCase) &&
            !url.StartsWith("http://", StringComparison.OrdinalIgnoreCase) &&
            !url.StartsWith("https://", StringComparison.OrdinalIgnoreCase))
        {
            throw new ArgumentException("Protocolo invalido (use rtsp://, rtmp:// ou http://).");
        }
        return url;
    }
}
