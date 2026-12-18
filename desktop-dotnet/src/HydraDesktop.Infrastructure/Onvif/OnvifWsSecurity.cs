using System.Security.Cryptography;
using System.Text;

namespace HydraDesktop.Infrastructure.Onvif;

public static class OnvifWsSecurity
{
    public static string BuildHeader(string username, string password)
    {
        if (string.IsNullOrWhiteSpace(username))
            return string.Empty;

        var created = DateTime.UtcNow.ToString("yyyy-MM-ddTHH:mm:ssZ");
        var nonceBytes = RandomNumberGenerator.GetBytes(16);
        var nonceB64 = Convert.ToBase64String(nonceBytes);

        var createdBytes = Encoding.UTF8.GetBytes(created);
        var passBytes = Encoding.UTF8.GetBytes(password ?? string.Empty);
        var combined = new byte[nonceBytes.Length + createdBytes.Length + passBytes.Length];
        Buffer.BlockCopy(nonceBytes, 0, combined, 0, nonceBytes.Length);
        Buffer.BlockCopy(createdBytes, 0, combined, nonceBytes.Length, createdBytes.Length);
        Buffer.BlockCopy(passBytes, 0, combined, nonceBytes.Length + createdBytes.Length, passBytes.Length);

        var digestB64 = Convert.ToBase64String(SHA1.HashData(combined));

        return $"""
            <s:Header>
              <Security s:mustUnderstand="1" xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd" xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">
                <UsernameToken>
                  <Username>{System.Security.SecurityElement.Escape(username)}</Username>
                  <Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">{digestB64}</Password>
                  <Nonce EncodingType="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary">{nonceB64}</Nonce>
                  <wsu:Created>{created}</wsu:Created>
                </UsernameToken>
              </Security>
            </s:Header>
            """;
    }
}
