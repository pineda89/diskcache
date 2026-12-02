# diskcache: diseño

Una caché en disco de un solo proceso, en Go, que guarda los payloads en un
fichero por partición y mantiene en RAM unos ~2,5 bytes por clave gracias a un
filtro Bloom. Es la versión simplificada de `apps-rest-api-diskcache` para una
entrada de blog.

## Por qué

El post cuenta tres ideas, y el código existe para enseñarlas con números:

1. **Un fichero por partición, no por clave.** Con un fichero por clave el
   número de inodos crece con las claves y el page cache del kernel deja de
   retenerlos: cada lectura paga directorio + inodo + datos.
2. **El índice vive en disco.** Un índice en RAM (`map` de clave a ubicación)
   también crece con las claves. Lo sacamos a ficheros inmutables ordenados.
3. **El Bloom es lo que hace viable lo anterior.** Sin él, cada lookup leería
   un bloque de cada segmento. Con él, en RAM queda solo el filtro (~20 bits
   por clave) y la primera clave de cada bloque, y casi todas las consultas a
   segmentos que no tienen la clave se resuelven sin tocar disco.

Éxito: el benchmark muestra, frente a un baseline ingenuo, inodos acotados,
bytes de heap por clave constantes y bajos, y ~1 lectura de bloque por lookup.

## Objetivos

- Librería Go (`github.com/pineda89/diskcache`) con `Open`, `Put`, `Get`,
  `Close`.
- Formato en disco del mismo estilo que el original (no compatible byte a
  byte: no hace falta).
- Un baseline ingenuo con la misma interfaz y un `cmd/bench` que compara ambos.
- Legible: el código se cita en el post.

## No objetivos

- Servidor HTTP/gRPC, Kafka, replicación, varios volúmenes, proxy.
- Borrado explícito, tombstones, marcadores.
- Compactación.
- TTL por clave (el TTL es fijo por caché).
- Durabilidad fuerte: es una caché, perder las últimas escrituras en un crash
  es aceptable.

## Anti-objetivos

- Que el código del post sea tan grande que tape las tres ideas. Si una pieza
  no ayuda a contarlas, fuera.
- Números de benchmark que no se puedan reproducir con un comando.

## Enfoques considerados

- **A. Partición horaria con `.dat` + `.idx` sellado (elegido).** El `.dat`
  hace de WAL, la hora en curso vive en un `map`, al cambiar de hora se sella
  un índice ordenado con Bloom. Lo caducado se borra por partición entera, sin
  compactación. ~400–500 líneas.
- **B. Mini-LSM fiel** (WAL aparte, memtable, sellado, compactación). Más
  parecido a producción, pero triplica el código y la compactación se come el
  post.
- **C. Fichero por clave + Bloom.** Enseña el Bloom pero deja sin resolver lo
  de los inodos.

Elegimos A: cuenta las tres ideas con el mínimo código.

## Diseño

### Particiones

Una partición por hora de escritura, nombrada `AAAAMMDDhh` (UTC). El TTL es
fijo y se redondea a horas: una partición se borra entera cuando
`inicio + 1h + TTL < ahora`. Una clave vive por tanto entre TTL y TTL+1h.
Solo hay una partición abierta para escritura: la de la hora en curso.

Ficheros en `dir/`:

- `AAAAMMDDhh.dat`: payloads, append-only.
- `AAAAMMDDhh.idx`: índice sellado. Solo existe para particiones cerradas.
  Se escribe a `.idx.tmp`, `fsync`, `rename`.

### Registro en `.dat`

```
magic "DCS1" (4) | hash de la clave (8) | longitud (4) | crc32 del payload (4) | payload
```

Little endian. El hash es FNV-1a de 64 bits sobre la clave. El hash va en el
registro para poder reconstruir el índice leyendo solo el `.dat`; el crc
convierte un offset erróneo o una cola rota en un error y no en datos ajenos.

Las colisiones de 64 bits se ignoran (con 10⁸ claves la probabilidad es
~3·10⁻⁴); se deja anotado en el código.

### Registro en `.idx`

```
hash (8) | offset en el .dat (4) | longitud (4)      = 16 bytes
```

Ordenados por hash; ante el mismo hash queda solo el último escrito (el
último `Put` gana). Se leen en bloques de 4 KiB = 256 registros. Offset de 32
bits: una partición está limitada a 4 GiB (atajo anotado en el código; si un
`Put` lo excede, devuelve error).

### En RAM

- **Partición abierta:** `map[uint64]loc` (offset, longitud). Es lo único que
  crece con las claves, y solo con las de la última hora.
- **Cada partición sellada:** un Bloom bloqueado (20 bits por clave, 7 sondas
  dentro de una línea de caché de 64 bytes, como el original: el hash se mezcla
  con un finalizador tipo splitmix antes de derivar bloque y sondas; el
  original mide 0,033 % de falsos positivos así) y `fences`: el
  primer hash de cada bloque de 4 KiB (8 bytes / 256 claves). Más dos
  `*os.File` abiertos.

El Bloom no se persiste: al abrir se reconstruye leyendo cada `.idx` de forma
secuencial.

### Put(key, value)

1. Bajo un mutex: si la hora cambió, sellar la partición abierta y borrar las
   caducadas (ver Sellado).
2. Append del registro al `.dat` abierto (sin `fsync`).
3. `memtable[hash] = loc`.

### Get(key)

1. Memtable de la partición abierta: si está, leer el payload.
2. Si no, particiones selladas de la más nueva a la más vieja, ignorando las
   caducadas aunque sigan en disco:
   - Bloom dice no → siguiente.
   - Búsqueda binaria en `fences` → leer un bloque del `.idx` (`ReadAt`) →
     búsqueda binaria del hash dentro del bloque.
   - Si está: leer el payload del `.dat`, validar magic, hash y crc, devolver.
3. Ninguna lo tiene: miss.

La primera que tiene la clave gana: una más nueva siempre sobrescribe.
Las lecturas de particiones selladas no toman el mutex de escritura (los
ficheros sellados son inmutables); la lista de particiones se protege con un
`RWMutex`.

### Sellado

Al detectar el cambio de hora en `Put` o `Get` (síncrono, bajo el mutex):
ordenar el memtable por hash, escribir el `.idx`, construir Bloom y fences,
abrir el `.dat` de la nueva hora. Después, cerrar y borrar (`.dat` + `.idx`)
las particiones caducadas.

### Open(dir, ttl)

- Para cada `.dat` sin `.idx` de una hora pasada: reconstruir el índice
  leyendo el `.dat` y sellarlo.
- Para el `.dat` de la hora en curso: reconstruir el memtable leyéndolo. Una
  cola rota (registro incompleto o crc malo al final) se trunca.
- Cargar Bloom y fences de cada `.idx` vivo; borrar las caducadas.

### Reloj

`Options.Now func() time.Time` (por defecto `time.Now`), para que tests y
benchmark puedan simular 24 horas en segundos.

### Estadísticas

`Stats()` devuelve contadores: claves en memtable, particiones selladas,
lecturas de bloque de `.idx`, falsos positivos del Bloom (bloque leído sin
encontrar la clave). El benchmark los usa.

## Baseline ingenuo

Paquete `naive`, misma interfaz: un fichero por clave en
`dir/AAAAMMDDhh/<hash hex>` y un `map[string]time.Time` en RAM con la
expiración de cada clave. Representa "fichero por clave + índice en memoria".

## Benchmark (`cmd/bench`)

Flags: `-keys` (por defecto 1M), `-value` (tamaño en bytes, por defecto 1024),
`-hours` (por defecto 24). El TTL es igual a `-hours`, así que nada caduca
durante la medida. Reparte las escrituras entre las horas simuladas con el
reloj falso y, antes de medir, avanza el reloj una hora más para que todo
quede sellado. Para cada implementación imprime:

- ficheros en disco (≈ inodos),
- bytes de heap por clave tras `runtime.GC()` (`HeapAlloc` antes/después),
  con todo sellado; y aparte el coste por clave del memtable de la hora
  abierta, medido antes de sellar la última hora, para que el post dé las dos
  cifras sin mezclarlas,
- latencia media y p99 de `Get` de aciertos aleatorios y de fallos,
- lecturas de bloque por `Get` (solo diskcache).

Salida en una tabla markdown lista para pegar en el post.

Se ejecuta con un comando (`make bench`) dentro de Docker, sobre Linux/ext4
(el directorio de datos en un volumen del contenedor, no en un bind mount de
macOS) y con `--memory=256m`. El límite del cgroup acota también la caché de
páginas, así que el working set no cabe en memoria y la diferencia de latencia
entre fichero-por-clave y segmentos se ve de verdad, como en la prueba de
concepto del original. Los inodos se cuentan dentro del contenedor.
`go run ./cmd/bench` sigue funcionando en local para desarrollo.

## Tests

- Put/Get en la partición abierta y en selladas.
- Sobrescritura entre particiones: gana la más nueva.
- Reapertura: los datos siguen ahí (memtable reconstruido, sellado pendiente
  hecho).
- Expiración: la partición caducada no responde y se borra.
- Cola rota en el `.dat`: se trunca al abrir.
- Bloom: tasa de falsos positivos medida bajo ~0,1 %.

## Queda para quien lo construya

Nombres internos, organización en ficheros dentro del paquete, formato exacto
de la tabla del benchmark.
