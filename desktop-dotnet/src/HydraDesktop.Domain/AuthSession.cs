namespace HydraDesktop.Domain;

public sealed record AuthCredentials(string Username, string Password)
{
    public AuthCredentials Validate()
    {
        var user = (Username ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(user))
            throw new ArgumentException("Usuario obrigatorio.");
        if (string.IsNullOrEmpty(Password))
            throw new ArgumentException("Senha obrigatoria.");
        return new AuthCredentials(user, Password);
    }
}

public sealed record AuthSession(string Username, string StorageMode, int CameraCount);

public sealed record CloudServerConfig(string ServerUrl, string ApiUser, string ApiToken)
{
    public static CloudServerConfig Empty => new(string.Empty, string.Empty, string.Empty);

    public CloudServerConfig Validate()
    {
        var url = (ServerUrl ?? string.Empty).Trim().TrimEnd('/');
        if (!url.StartsWith("http://", StringComparison.OrdinalIgnoreCase) &&
            !url.StartsWith("https://", StringComparison.OrdinalIgnoreCase))
            throw new ArgumentException("URL do servidor deve iniciar com http:// ou https://");

        if (string.IsNullOrWhiteSpace(ApiToken) && string.IsNullOrWhiteSpace(ApiUser))
            throw new ArgumentException("Informe usuario ou token do servidor.");

        return new CloudServerConfig(url, (ApiUser ?? string.Empty).Trim(), (ApiToken ?? string.Empty).Trim());
    }
}
