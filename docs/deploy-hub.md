# Desplegar el hub de sync en Google Cloud (Always Free) con HTTPS

Esta guía despliega el **hub de sincronización** de kandel en una VM `e2-micro`
del *Always Free* de Google Cloud, con TLS terminado por **Caddy** (certificado
Let's Encrypt automático). El hub es un proceso aparte del daemon local: no corre
lógica de dominio, solo guarda el change-feed y arbitra por LWW (ver
`internal/hub`).

> **Modelo de seguridad.** El acceso al hub se controla con el `sync_token`: es a
> la vez el *namespace* del usuario y su secreto de acceso. Quien conozca el token
> tiene lectura + escritura de esa partición. Por eso:
> - El token debe ser de **alta entropía** — genéralo con `kandel config gen-token`,
>   nunca lo escribas a mano.
> - El hub **solo** debe exponerse por **HTTPS**. Nunca en HTTP plano a internet:
>   el token viaja en cada petición.
> - Usa el **mismo** token en todas tus máquinas para compartir memorias entre ellas.

---

## 1. Crear la VM Always Free

En Google Cloud, crea una instancia de Compute Engine:

- **Tipo de máquina:** `e2-micro` (elegible para *Always Free*).
- **Región:** una de las gratuitas — `us-west1`, `us-central1` o `us-east1`.
  Fuera de esas regiones la `e2-micro` **no** es gratis.
- **SO:** Debian o Ubuntu LTS.
- **Disco:** el disco de arranque persiste entre reinicios; ahí vive `hub.db`.
  No hace falta disco extra para el tamaño de un hub personal (SQLite de KB a MB).

Reserva una **IP externa estática** y apunta un **dominio** (registro `A`) a esa
IP. Caddy necesita un dominio para emitir el certificado.

## 2. Abrir solo los puertos de TLS/ACME

En el firewall de GCP (reglas de ingreso), abre únicamente:

- **443/tcp** (HTTPS).
- **80/tcp** (validación ACME de Let's Encrypt).

**No abras el 8766** (el puerto del hub). El hub escuchará en *loopback* y solo
Caddy —en la misma máquina— le hablará.

## 3. Instalar el binario del hub

Copia el binario `kandel` a la VM (compílalo con `CGO_ENABLED=0` para un binario
estático) y colócalo en `/usr/local/bin/kandel`.

El hub escucha **solo en loopback** por defecto (`sync_hub_addr = 127.0.0.1:8766`),
así que no es accesible directamente desde internet, solo a través de Caddy. No
cambies esa dirección salvo que uses TLS nativo (ver la sección 5b). Si el hub
arranca escuchando fuera de loopback sin TLS, lo avisa en el log.

> El rate limit por IP del hub está activo por defecto (120 req/min por IP). Se
> ajusta con `sync_hub_rate` (0 lo desactiva). Detrás de Caddy, el hub identifica
> la IP real del cliente por la cabecera `X-Forwarded-For` que pone el proxy.

## 4. Correr el hub como servicio (systemd)

Crea un usuario de servicio y define el directorio de datos (donde vivirá
`hub.db`):

```bash
sudo useradd --system --home /var/lib/kandel --create-home kandel
```

`/etc/systemd/system/kandel-hub.service`:

```ini
[Unit]
Description=kandel sync hub
After=network-online.target
Wants=network-online.target

[Service]
User=kandel
Environment=KANDEL_DATA_DIR=/var/lib/kandel
ExecStart=/usr/local/bin/kandel serve --sync-hub
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

`KANDEL_DATA_DIR` fija dónde se abre `hub.db` (aquí `/var/lib/kandel/hub.db`), en
el disco persistente de la VM.

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now kandel-hub
sudo systemctl status kandel-hub    # debe estar "active (running)"
```

## 5. Caddy: HTTPS automático como reverse proxy

Instala Caddy ([caddyserver.com/docs/install](https://caddyserver.com/docs/install)).

`/etc/caddy/Caddyfile`:

```caddy
hub.tudominio.com {
    reverse_proxy 127.0.0.1:8766
}
```

```bash
sudo systemctl reload caddy
```

Caddy obtiene y renueva el certificado de Let's Encrypt solo, termina el TLS en
`:443` y reenvía en claro a `127.0.0.1:8766` (loopback, en la misma máquina). Pone
`X-Forwarded-For` con la IP real del cliente, que el rate limit del hub usa.

## 5b. Alternativa sin dominio: TLS nativo (LAN o Tailscale)

Si no tienes un dominio público (p. ej. el hub vive en una PC de tu casa y tus
máquinas llegan por la LAN o por Tailscale), el hub puede servir HTTPS por sí
mismo, sin Caddy:

```bash
kandel config set sync_hub_addr :8766
kandel config set sync_hub_tls_cert /ruta/cert.pem
kandel config set sync_hub_tls_key  /ruta/key.pem
kandel serve --sync-hub           # o con --tls-cert/--tls-key en la línea de comandos
```

Con Tailscale, `tailscale cert <nombre>.ts.net` emite un certificado válido para el
nombre de la máquina; los clientes usan `sync_url https://<nombre>.ts.net:8766`.
Con TLS nativo el rate limit usa la IP real de la conexión (ignora
`X-Forwarded-For`, que solo se acepta si la petición llega desde loopback, es decir,
desde un proxy en la misma máquina).

## 6. Configurar los clientes (tus máquinas)

En cada máquina desde la que sincronizas (laptop, escritorio):

```bash
kandel config set sync_url https://hub.tudominio.com
kandel config set sync_token <EL-MISMO-TOKEN-EN-TODAS>
# opcional: activar los disparadores automáticos (push al cerrar, pull al iniciar)
kandel config set sync_auto true
```

Genera el token **una vez** con `kandel config gen-token` y copia esa misma cadena
al resto de máquinas. Verifica:

```bash
kandel sync status     # conexión con el hub, pendientes, cursor y huella del token
kandel sync            # debe reportar subidas/bajadas, no un error de conexión
```

`kandel sync status` muestra una **huella** del token (8 caracteres) sin revelarlo:
todas tus máquinas deben mostrar la misma. Un token distinto no da error: abre otro
espacio vacío en el hub y las máquinas dejan de verse sin aviso.

El **primer** `kandel sync` de cada máquina contra un hub publica **todas** sus
memorias (no solo las que están en la cola de cambios), así que las memorias
anteriores a configurar el sync también llegan al hub. Los siguientes syncs solo
suben lo cambiado.

---

## Comprobaciones rápidas

- **Proceso vivo:** `curl https://hub.tudominio.com/healthz` debe responder
  `{"status":"ok"}` (no pide token).
- **HTTPS vivo:** `curl -i https://hub.tudominio.com/memory/<token>/changes?since=0`
  con `Authorization: Bearer <token>` debe responder `200` y un JSON de cambios.
- **Sin token → 401:** la misma URL sin el Bearer correcto debe dar `401`.
- **Puerto del hub cerrado:** desde fuera, `:8766` no debe responder (solo `:443`).
- **Persistencia:** reinicia la VM; `hub.db` y las memorias del hub deben seguir ahí.

## Notas

- **Solo se replican memorias.** Sesiones y prompts no viajan al hub (por diseño).
- El hub arbitra por **LWW** sobre `updated_at`: reenviar filas iguales o más
  viejas no hace daño (idempotente).
- **Reposición completa:** `kandel sync --full` vuelve a publicar todas las
  memorias (vivas y borradas) y baja el feed entero desde cero. Úsalo si sospechas
  que falta algo en el hub o en una máquina; es idempotente.
- **Si el hub pierde su base** (se borra `hub.db` o se restaura un backup viejo), el
  primer sync de cada máquina lo detecta ("el hub perdió su historial") y vuelve a
  publicar todo solo. Haz un `kandel sync` en cada máquina para reponerlo entero.
- **Backup del hub:** basta con copiar `hub.db` con el servicio detenido
  (`systemctl stop kandel-hub`); el hub se apaga de forma ordenada con SIGTERM.
- El pull se sirve **paginado** (500 filas por página): un arranque en frío con
  miles de memorias no genera respuestas gigantes.
- El rate limit es **defensa en profundidad**, no la seguridad primaria: esa es la
  entropía del token. No bajes la guardia con tokens débiles por tenerlo activo.
