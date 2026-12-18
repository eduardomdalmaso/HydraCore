using Microsoft.Data.Sqlite;
using HydraDesktop.Application.Ports;
using HydraDesktop.Domain;
using HydraDesktop.Infrastructure.Onvif;

namespace HydraDesktop.Infrastructure.Persistence;

public sealed class SqliteLocalStore : IAuthRepository, ICameraCatalogRepository, IDisposable
{
    private readonly SqliteConnection _conn;
    private readonly object _lock = new();

    public SqliteLocalStore(string dbPath = "hydra_desktop.db")
    {
        _conn = new SqliteConnection($"Data Source={dbPath};Pooling=False");
        _conn.Open();
        ExecuteBatch("""
            PRAGMA journal_mode=WAL;
            PRAGMA synchronous=NORMAL;
            CREATE TABLE IF NOT EXISTS users (
                username TEXT PRIMARY KEY,
                password TEXT NOT NULL
            );
            CREATE TABLE IF NOT EXISTS cameras (
                stream_id TEXT PRIMARY KEY,
                name TEXT NOT NULL,
                source_url TEXT NOT NULL,
                substream_url TEXT NOT NULL DEFAULT '',
                ingest_fps REAL NOT NULL DEFAULT 15.0,
                protocol TEXT NOT NULL DEFAULT 'RTSP',
                sync_status TEXT NOT NULL DEFAULT 'PENDING'
            );
            CREATE TABLE IF NOT EXISTS cloud_server_config (
                id INTEGER PRIMARY KEY CHECK (id = 1),
                server_url TEXT NOT NULL DEFAULT '',
                api_user TEXT NOT NULL DEFAULT '',
                api_token TEXT NOT NULL DEFAULT ''
            );
            INSERT OR IGNORE INTO users (username, password) VALUES ('admin', 'admin');
            """);
    }

    public AuthSession AuthenticateLocal(AuthCredentials creds)
    {
        lock (_lock)
        {
            using var cmd = _conn.CreateCommand();
            cmd.CommandText = "SELECT password FROM users WHERE username = $u";
            cmd.Parameters.AddWithValue("$u", creds.Username);
            var stored = cmd.ExecuteScalar() as string;
            if (stored != creds.Password)
                throw new InvalidOperationException("Usuario ou senha invalidos.");

            using var countCmd = _conn.CreateCommand();
            countCmd.CommandText = "SELECT COUNT(*) FROM cameras";
            var count = Convert.ToInt32(countCmd.ExecuteScalar() ?? 0);
            return new AuthSession(creds.Username, "SQLITE WAL (LOCAL)", count);
        }
    }

    public void SaveCloudConfig(CloudServerConfig config)
    {
        lock (_lock)
        {
            using var cmd = _conn.CreateCommand();
            cmd.CommandText = """
                INSERT INTO cloud_server_config (id, server_url, api_user, api_token)
                VALUES (1, $url, $usr, $tok)
                ON CONFLICT(id) DO UPDATE SET
                    server_url = excluded.server_url,
                    api_user = excluded.api_user,
                    api_token = excluded.api_token;
                """;
            cmd.Parameters.AddWithValue("$url", config.ServerUrl);
            cmd.Parameters.AddWithValue("$usr", config.ApiUser);
            cmd.Parameters.AddWithValue("$tok", config.ApiToken);
            cmd.ExecuteNonQuery();
        }
    }

    public CloudServerConfig LoadCloudConfig()
    {
        lock (_lock)
        {
            using var cmd = _conn.CreateCommand();
            cmd.CommandText = "SELECT server_url, api_user, api_token FROM cloud_server_config WHERE id = 1";
            using var r = cmd.ExecuteReader();
            if (!r.Read()) return CloudServerConfig.Empty;
            return new CloudServerConfig(r.GetString(0), r.GetString(1), r.GetString(2));
        }
    }

    public IReadOnlyList<CameraRegistration> ListAll()
    {
        lock (_lock)
        {
            var list = new List<CameraRegistration>();
            using var cmd = _conn.CreateCommand();
            cmd.CommandText = "SELECT stream_id, name, source_url, substream_url, ingest_fps, protocol FROM cameras ORDER BY stream_id";
            using var r = cmd.ExecuteReader();
            while (r.Read())
            {
                var proto = Enum.TryParse<StreamProtocol>(r.GetString(5), true, out var p) ? p : StreamProtocol.Rtsp;
                list.Add(new CameraRegistration(r.GetString(0), r.GetString(1), r.GetString(2), r.GetString(3), r.GetDouble(4), proto));
            }
            return list;
        }
    }

    public void Create(CameraRegistration camera)
    {
        lock (_lock)
        {
            using var check = _conn.CreateCommand();
            check.CommandText = "SELECT COUNT(*) FROM cameras WHERE stream_id = $id";
            check.Parameters.AddWithValue("$id", camera.StreamId);
            if (Convert.ToInt32(check.ExecuteScalar() ?? 0) > 0)
                throw new InvalidOperationException($"Ja existe uma camera com ID '{camera.StreamId}'.");

            InsertCamera(camera);
        }
    }

    public void Update(string originalStreamId, CameraRegistration updated)
    {
        lock (_lock)
        {
            using var cmd = _conn.CreateCommand();
            cmd.CommandText = """
                UPDATE cameras SET
                    stream_id = $newId,
                    name = $name,
                    source_url = $main,
                    substream_url = $sub,
                    ingest_fps = $fps,
                    protocol = $proto,
                    sync_status = 'PENDING'
                WHERE stream_id = $origId;
                """;
            cmd.Parameters.AddWithValue("$origId", originalStreamId);
            cmd.Parameters.AddWithValue("$newId", updated.StreamId);
            cmd.Parameters.AddWithValue("$name", updated.Name);
            cmd.Parameters.AddWithValue("$main", updated.SourceUrl);
            cmd.Parameters.AddWithValue("$sub", updated.SubstreamUrl);
            cmd.Parameters.AddWithValue("$fps", updated.IngestFps);
            cmd.Parameters.AddWithValue("$proto", updated.Protocol.ToString().ToUpperInvariant());
            if (cmd.ExecuteNonQuery() == 0)
                throw new InvalidOperationException($"Camera '{originalStreamId}' nao encontrada para alteracao.");
        }
    }

    public void Delete(string streamId)
    {
        lock (_lock)
        {
            using var cmd = _conn.CreateCommand();
            cmd.CommandText = "DELETE FROM cameras WHERE stream_id = $id";
            cmd.Parameters.AddWithValue("$id", streamId);
            if (cmd.ExecuteNonQuery() == 0)
                throw new InvalidOperationException($"Camera '{streamId}' nao encontrada.");
        }
    }

    public Task<IReadOnlyList<OnvifDeviceCandidate>> DiscoverOnvifAsync(CancellationToken ct = default) =>
        OnvifLanScanner.ScanLanAsync(ct);

    public Task<OnvifDeviceCandidate> ProbeOnvifAsync(string ipOrXAddr, string username, string password, CancellationToken ct = default) =>
        OnvifLanScanner.ProbeAsync(ipOrXAddr, username, password, ct);

    private void InsertCamera(CameraRegistration camera)
    {
        using var cmd = _conn.CreateCommand();
        cmd.CommandText = """
            INSERT INTO cameras (stream_id, name, source_url, substream_url, ingest_fps, protocol, sync_status)
            VALUES ($id, $name, $main, $sub, $fps, $proto, 'PENDING');
            """;
        cmd.Parameters.AddWithValue("$id", camera.StreamId);
        cmd.Parameters.AddWithValue("$name", camera.Name);
        cmd.Parameters.AddWithValue("$main", camera.SourceUrl);
        cmd.Parameters.AddWithValue("$sub", camera.SubstreamUrl);
        cmd.Parameters.AddWithValue("$fps", camera.IngestFps);
        cmd.Parameters.AddWithValue("$proto", camera.Protocol.ToString().ToUpperInvariant());
        cmd.ExecuteNonQuery();
    }

    private void ExecuteBatch(string sql)
    {
        using var cmd = _conn.CreateCommand();
        cmd.CommandText = sql;
        cmd.ExecuteNonQuery();
    }

    public void Dispose() => _conn.Dispose();
}
