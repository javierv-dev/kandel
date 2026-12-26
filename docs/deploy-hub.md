# Desplegar el hub de sync

## Elegir el modo

| | `relay` (puente) | `backup` (respaldo, por defecto) |
|---|---|---|
| Dónde guarda | Solo en RAM | En `hub.db`, con copias diarias |
| Al apagarlo | Se vacía; cada PC vuelve a publicar lo suyo | Conserva todo |
| Si pierdes una PC | Recuperas solo lo que tenga otra PC | Recuperas lo que esa PC haya sincronizado |
| Uso típico | En una de tus PC, para pasar memorias a la otra | En un servidor siempre encendido |

```bash
kandel serve --sync-hub --mode relay    # o --mode backup
```

También se puede fijar con `kandel config set sync_hub_mode relay`; `--mode` tiene prioridad.
`kandel sync status` muestra el modo del hub y si ya recibió todas las memorias de la máquina.

Para cambiar de modo o de servidor, apunta `sync_url` al hub nuevo y ejecuta `kandel sync` en cada PC:
se publica todo de nuevo.

## Modo puente entre dos PC con Tailscale

[Tailscale](https://tailscale.com) une tus máquinas en una red privada y pone el HTTPS, sin dominio ni
puertos abiertos. En ambas PC, haz antes una copia con `kandel backup <archivo>`.

**PC que hospeda el hub:**

```bash
kandel config gen-token                          # genera el token; úsalo en las dos PC
kandel config set sync_token <token>
kandel config set sync_url http://127.0.0.1:8766
kandel serve --sync-hub --mode relay             # déjalo corriendo en otra terminal
tailscale serve --bg 8766                        # muestra la URL https://<pc>.<red>.ts.net
kandel sync
```

`--bg` mantiene la publicación tras reiniciar, pero no arranca el hub: en Windows, crea una tarea
programada al iniciar sesión.

**La otra PC:**

```bash
kandel config set sync_token <el mismo token>
kandel config set sync_url https://<pc>.<red>.ts.net
kandel sync
```

Vuelve a ejecutar `kandel sync` en la primera para que reciba lo de la segunda. Las dos deben mostrar la
misma huella del token en `kandel sync status`. Después, activa `sync_auto` en ambas: envían y reciben
solas cada `sync_interval`. Si el hub está apagado, los cambios esperan en cada PC.

Usa el mismo proveedor de embeddings en las dos PC: los vectores no viajan, cada una calcula los suyos.

## Modo respaldo en Google Cloud (Always Free) con HTTPS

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
ExecStart=/usr/local/bin/kandel serve --sync-hub --mode backup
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

## Copias y restauración (modo respaldo)

El hub copia `hub.db` al arrancar, si la última copia ya venció, y luego cada día. No hace falta
detenerlo.

| Clave | Por defecto | Qué hace |
|---|---|---|
| `sync_hub_backup_dir` | `<datos>/hub-backups` | Carpeta de las copias |
| `sync_hub_backup_interval` | `24h` | Cada cuánto copia; `0` lo desactiva |
| `sync_hub_backup_keep` | `14` | Cuántas copias conserva |

```bash
# copia manual, también con el hub en marcha
sudo -u kandel env KANDEL_DATA_DIR=/var/lib/kandel kandel hub backup

# restaurar, con el hub detenido
sudo systemctl stop kandel-hub
sudo -u kandel env KANDEL_DATA_DIR=/var/lib/kandel kandel hub restore <copia>
sudo systemctl start kandel-hub
```

`restore` comprueba la copia y conserva el `hub.db` anterior. Después, cada PC publica lo que falte en su
siguiente sync.

- **Lleva las copias a otro equipo.** Si están en el mismo disco, se pierden con él. Contienen tus
  memorias sin cifrar.
- **No deshacen cambios.** Protegen de perder o dañar `hub.db`; si editaste o borraste una memoria, las
  PC vuelven a publicar ese cambio. Para recuperar una borrada, usa `mem_restore`.

---

## Comprobaciones rápidas

- **Proceso vivo:** `curl https://hub.tudominio.com/healthz` debe responder
  con `"status":"ok"` y el modo del hub (no pide token).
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
- **Actualizar desde v9.12.1 o anterior:** actualiza todas las máquinas. Una memoria restaurada con una
  versión anterior no revive en las demás, y al actualizar puede aparecer como conflicto. Para
  conservarla: `kandel sync conflicts --keep <sync_id>`.
- El pull se sirve **paginado** (500 filas por página): un arranque en frío con
  miles de memorias no genera respuestas gigantes.
- El rate limit es **defensa en profundidad**, no la seguridad primaria: esa es la
  entropía del token. No bajes la guardia con tokens débiles por tenerlo activo.
