# Decisiones técnicas

Este documento explica las decisiones de mayor impacto del servicio: qué problema resolvía cada una, qué se eligió y qué cuesta. El comportamiento exacto (estados, matriz del proveedor, errores) está en [`spec.md`](spec.md); el contrato HTTP, en [`../api/openapi.yaml`](../api/openapi.yaml).

El código de producción solo cita identificadores publicados en [`spec.md`](spec.md). Los tests, en cambio, llevan en su nombre o en sus comentarios identificadores del proceso de desarrollo (`C-01`, `H-01`, `ADR-0005`…). La [tabla del final](#identificadores-citados-en-el-código) dice a qué sección de este documento corresponde cada uno.

## Contenido

1. [Precisión monetaria](#1-precisión-monetaria)
2. [Arquitectura](#2-arquitectura)
3. [Proveedor externo](#3-proveedor-externo)
4. [Estados y reintentos](#4-estados-y-reintentos)
5. [Persistencia](#5-persistencia)
6. [Presupuesto de tiempos](#6-presupuesto-de-tiempos)

---

## 1. Precisión monetaria

**Problema.** El reto manda montos como números JSON (`1500.00`). Si se leen como `float64`, `0.1 + 0.2` no da `0.3` y un límite como `10,000.00` deja de ser exacto en la frontera. En un sistema que mueve dinero, un centavo de diferencia es un defecto, no un redondeo.

**Decisión.** El tipo `domain.Money` guarda **centavos en un `int64`**: `1500.00` es `150000`. El JSON se lee desde el **texto** del número, nunca pasando por `float64`:

- Máximo 2 decimales (`10.001` y también `10.000` son error de formato).
- Sin exponente (`1e3`), sin ceros a la izquierda y con control de overflow.
- Un string o `null` en `amount` es un 400.
- Se serializa siempre con 2 decimales (`1500.00`, `5500.00`), igual que el ejemplo del reto.
- En PostgreSQL es `BIGINT` (`amount_cents`, `balance_after_cents`).

El `balance` del proveedor se lee con el mismo parser. Si no cumple (exponente, más de 2 decimales, fuera de rango), la aprobación no se puede registrar con exactitud y la transacción queda `UNKNOWN`.

Cero y negativos son `Money` válidos: rechazarlos es una **regla de negocio** (422), no de formato (400). Así cada capa decide una sola cosa.

**Por qué.** Con una sola moneda de 2 decimales, un entero es la representación más simple que es exacta. Comparar `amount > 100` o `amount ≤ 1_000_000` es aritmética entera.

**Ventajas.** Exacto, rápido, sin dependencias y fácil de probar: el parser tiene tests table-driven y un fuzz test (`make fuzz`). La respuesta del proveedor (`balance`) se lee con el mismo parser, así que tampoco entra un `float64` por ahí.

**Trade-offs.**

- La escala (2 decimales) está fija. Otra moneda con 0 o 3 decimales exigiría revisar el tipo.
- `CREDIT` no tiene límite (regla del reto), así que se acepta hasta el máximo de `int64` en centavos. Por encima de 2^53 centavos, un proveedor que lea el JSON como `double` redondearía el monto. No es un problema de este servicio, pero sí del sistema completo.

**Alternativas descartadas.** `shopspring/decimal` (una dependencia para un problema que un `int64` ya resuelve) y `NUMERIC(18,2)` en la base (válido, pero en Go seguiría haciendo falta un tipo exacto).

**En producción.** Para multi-moneda, un `Money{units int64, currency}` con la escala tomada de ISO 4217. Y acordar con el proveedor un tope de monto, o que transporte los montos como string.

---

## 2. Arquitectura

**Problema.** El servicio tiene tres cosas que conviene aislar: reglas de negocio que deben probarse sin red ni base de datos, un proveedor HTTP que falla de muchas formas, y una base de datos. El reto valora explícitamente la separación de capas y la inversión de dependencias, pero también el pragmatismo.

**Decisión.** Hexagonal ligera, en cuatro paquetes:

| Paquete | Responsabilidad | Importa |
|---|---|---|
| `internal/domain` | `Money`, `Transaction` (inmutable, con sus transiciones `Mark*`), `Policy` (reglas de negocio) | Solo la stdlib |
| `internal/application` | Casos de uso `Execute` y `List`, **puertos** (interfaces) y errores tipados | `domain` |
| `internal/adapters/*` | `httpapi` (HTTP ↔ casos de uso), `provider` (cliente del proveedor + breaker), `postgres` (repositorio + migraciones) | `application`, `domain` |
| `cmd/api` | Configuración, cableado y apagado ordenado. No tiene lógica | Todo |

Las interfaces viven **en quien las consume** (`application`): `ProviderGateway`, `TransactionRepository`, `Clock` e `IDGenerator`. Son pequeñas (uno o dos métodos) y los adaptadores las implementan sin saber quién los usa.

**Por qué.** El caso de uso `Execute` es donde están las garantías importantes: el orden del flujo, "violación de regla ⇒ 0 llamadas al proveedor", el `id` generado antes de llamar, los reintentos del `INSERT`. Con los puertos en `application`, esas garantías se prueban con fakes escritos a mano (un proveedor que cuenta llamadas y guarda el body, un repositorio en memoria, reloj e IDs fijos), en milisegundos y sin Docker.

**Ventajas.**

- La dirección `adapters → application → domain` no es solo convención: el compilador rechaza un import al revés entre paquetes propios (sería un ciclo) y un test comprueba que `domain` solo importa la stdlib.
- El mapeo de errores a HTTP ocurre en un único lugar (`httpapi/problem.go`).
- Cambiar el proveedor o la base de datos no toca el dominio.

**Trade-offs.** Hay más archivos que en un `main.go` con handlers, y un poco de mapeo entre DTOs y dominio. Se mantuvo acotado: sin `pkg/`, sin paquetes `utils`, sin capa de "servicios" extra y sin frameworks web ni de inyección de dependencias. Una interfaz existe solo si tiene dos implementaciones reales (la de producción y el fake de test).

**En producción.** La misma estructura escala bien a más casos de uso. Lo que cambiaría es alrededor: métricas y trazas (OpenTelemetry) como decoradores de los puertos, y autenticación como middleware de `httpapi`.

---

## 3. Proveedor externo

**Problema.** El proveedor es quien mueve el dinero. Responde por HTTP y su contrato tiene dos formas: éxito (`200 APPROVED`) y fallo (`4xx/5xx REJECTED`). Pero en la red pasan muchas más cosas: timeouts, conexiones cortadas, HTML de un proxy, redirecciones, cuerpos contradictorios. Y el contrato **no tiene idempotency key**.

**Decisión.** Separar dos tipos de resultado:

- **Resultado de negocio confirmado.** `APPROVED` o `REJECTED` con un cuerpo que cumple el contrato y concuerda con el código HTTP. Un `REJECTED` (por ejemplo, `INSUFFICIENT_FUNDS`) **no es un error del servicio**: la transacción se crea, se persiste y se responde **201** con `status=REJECTED`. El reto pide "retornar la transacción creada con su estado".
- **Error técnico.** Todo lo demás. Se tipa en `application` (`ErrProviderUnavailable`, `ErrProviderTimeout`, `ErrProviderInvalidResponse`) y se traduce a 502/503/504.

El cliente (`adapters/provider`) clasifica **cualquier** respuesta con la matriz P-01…P-13 de la [spec §6.3](spec.md#63-matriz-completa). Algunas decisiones concretas:

- **Solo 4 campos** en la petición (`accountId`, `type`, `amount`, `currency`). `description` nunca sale del servicio; un test lo comprueba.
- **No se siguen redirecciones.** Un 302 convertiría el `POST` en `GET`; un 3xx se trata como respuesta inválida.
- **Lectura tolerante**: ignora campos desconocidos, no exige `Content-Type` y lee hasta 64 KiB. Lo contrario que el API, que es estricto con lo que recibe.
- **Contradicción ⇒ incierto.** Un `200` con `REJECTED`, o un `500` con `APPROVED`, no confirman nada: son `UNKNOWN`.
- **El `code` del proveedor es un string opaco**: se guarda tal cual, sin enum local que se desactualice.
- **El mock no tiene código propio.** Es WireMock con mappings JSON: un único endpoint con los cuerpos del reto, y el escenario se elige por `accountId`. Los casos que WireMock no reproduce bien (JSON roto, corte de conexión, redirecciones) se prueban con `httptest`.

**Por qué.** Si un `REJECTED` fuera un 4xx de nuestro API, el cliente no podría distinguir "tu petición está mal" de "el proveedor dijo que no". Y si los errores técnicos no estuvieran tipados, el handler tendría que adivinar si es seguro reintentar.

**Ventajas.** El cliente del API decide mirando `status`; el código HTTP le dice si hubo un problema técnico. Cada fila de la matriz tiene un test con su ID en el nombre.

**Trade-offs.** Un cliente que mire solo el código HTTP verá 201 en un rechazo. Está documentado en el OpenAPI y en el README.

**En producción.** Acordar con el proveedor una idempotency key y un endpoint de consulta por ID. Con eso, la mayoría de los `UNKNOWN` se podrían resolver automáticamente (ver §4).

---

## 4. Estados y reintentos

**Problema.** El reto define dos resultados, ejecutada y rechazada. Pero hay un tercer caso que en una fintech importa más que los otros dos: **no saber** si el proveedor ejecutó. El mock lo deja claro: `acc-timeout` **aprueba** a los 10 s, y nosotros dejamos de esperar a los 3 s. Si a eso lo llamáramos "fallido", un operador lo reintentaría y el cliente recibiría el dinero dos veces.

**Decisión.** Cuatro estados finales con significado fijo:

| Estado | Significado | ¿Se movió dinero? | ¿Reintentar? |
|---|---|---|---|
| `EXECUTED` | El proveedor confirmó la aprobación | Sí | No |
| `REJECTED` | El proveedor confirmó el rechazo | No | Solo si cambia algo (p. ej. hay fondos) |
| `FAILED` | La petición **seguro no llegó** al proveedor | No | Sí, es seguro |
| `UNKNOWN` | **No se sabe** si llegó ni si se ejecutó | Quizá | **Nunca automáticamente**: conciliar |

Regla general: **ante contradicción o duda, `UNKNOWN`**. Nunca se asume que no hubo ejecución.

**Reintentos.** Sin idempotency key, reenviar una petición que el proveedor pudo haber recibido puede duplicar el movimiento. Por eso:

- **Se reintenta una sola vez, y solo si la conexión no se pudo establecer** (error de *dial*). En ese caso la petición no salió.
- **Nunca** se reintenta ante un timeout con la conexión ya abierta, un 5xx, una respuesta inválida o un corte después de enviar.
- El orden de clasificación importa: **conexión → timeout → resto**. Un timeout *al conectar* es `FAILED`, no `UNKNOWN`.
- `net/http` puede reenviar un `POST` por su cuenta si lleva una cabecera `Idempotency-Key`. Por eso el cliente no la envía, y un test fija ese comportamiento.

**Circuit breaker** (`sony/gobreaker/v2`). Protege al proveedor y a nuestro pool durante un incidente:

- Abre con 5 fallos consecutivos, o con ≥ 20 peticiones en 60 s y ≥ 50 % de fallos.
- Queda abierto 30 s y luego deja pasar 3 peticiones de prueba.
- Envuelve la llamada completa, incluido el reintento de conexión: cada transacción cuenta como un éxito o un fallo.
- Cuentan como fallo los errores de red, timeouts, 5xx y respuestas inválidas. **Los 4xx no**: un "fondos insuficientes" viene de un proveedor sano.
- Abierto, responde 503 `FAILED` con `Retry-After` **sin llamar al proveedor**. Es un `FAILED` legítimo, porque la petición no salió. En half-open sin cupo responde igual.

**Por qué.** `status` tiene que bastar para decidir qué hacer. Con un solo estado de fallo, cada cliente tendría que leer `failureCode` para saber si puede reintentar, y `FAILED` dejaría de ser confiable.

**Ventajas.** `FAILED` se puede reintentar sin miedo. `UNKNOWN` queda guardado con su `transactionId` y aparece en `GET /transactions?status=UNKNOWN` para conciliarlo.

**Trade-offs.**

- Se prioriza no duplicar dinero sobre la tasa de éxito: un timeout le cuesta al cliente una respuesta 504 aunque el proveedor haya aprobado.
- Hoy la conciliación es manual.
- Con el breaker abierto se guarda una fila `FAILED` por request, por trazabilidad. A 580 rps son unas 17 mil filas en 30 s. Se aceptó.

**En producción.** Un proceso de conciliación que consulte al proveedor por cada `UNKNOWN` (requiere un endpoint de consulta que el contrato actual no tiene), un índice parcial `WHERE status = 'UNKNOWN'` y una alerta sobre la tasa de `UNKNOWN`.

---

## 5. Persistencia

**Problema.** El reto deja libre la persistencia y pide justificarla. Se escribe una fila por transacción, en alto volumen, y se consulta por cuenta, estado y tipo con paginación. Además el flujo del reto es "llamar al proveedor y **después** persistir": si la base falla en ese momento, el dinero ya se movió y no hay registro.

**Decisión.**

- **PostgreSQL 17** con **`pgx/v5`** y `pgxpool`.
- **SQL escrito a mano**, siempre parametrizado, y migraciones versionadas con `goose` embebidas en el binario.
- **Dos índices** alineados con las consultas:
  - `(account_id, created_at DESC, id DESC)` para filtrar por cuenta.
  - `(created_at DESC, id DESC)` para el listado sin cuenta.
- **Paginación sin `COUNT(*)`**: se piden `limit + 1` filas y `hasNext` dice si hay más.
- `CHECK` solo para **invariantes estructurales**: enums y la coherencia estado ↔ resultado (por ejemplo, solo `EXECUTED` tiene `providerTransactionId`). Las reglas de negocio no van en la base: cambiar un límite no debe exigir una migración.

**Por qué PostgreSQL.** Es un registro financiero: necesita ACID y durabilidad. Las consultas son relacionales y simples, y un índice compuesto las cubre exactamente. Tiene un camino de escalado conocido (particionado por fecha, réplicas de lectura) y está en el stack de Spin. Se descartaron in-memory y SQLite (no muestran nada sobre alto volumen) y MongoDB (el esquema es relacional y conviene que sea estricto).

**Por qué `pgx` y no un ORM.** Hay dos consultas. Un ORM escondería el SQL que justamente hay que poder leer y medir con `EXPLAIN`. `pgx` es el driver de referencia en Go, trae pool propio y cancela la consulta en el servidor cuando vence el contexto.

**Qué pasa si el `INSERT` falla después de ejecutar.** La brecha se **mitiga**, no se cierra:

1. El `id` (UUIDv7) se genera **antes** de llamar al proveedor.
2. El `INSERT` se reintenta hasta 2 veces (esperas de 100 ms y 400 ms) con la misma clave y `ON CONFLICT (id) DO NOTHING`, así que reintentar no duplica. Todo dentro de un plazo propio de 5 s.
3. La llamada al proveedor y el `INSERT` usan `context.WithoutCancel` con plazo propio: si el cliente se desconecta, el registro igual se intenta guardar.
4. Si aun así falla, se responde **500 `PERSISTENCE_FAILED`** con `transactionId`, el estado que no se pudo guardar y, si el proveedor aprobó, su `providerTransactionId`. El `detail` dice que no se debe repetir automáticamente; `transactionStatus` dice si la ejecución fue confirmada o es incierta. Además se loguea en `ERROR` con todo lo necesario para conciliar.

Antes de llamar al proveedor también se valida que todo el texto se pueda guardar (UTF-8 válido y sin NUL). Si no, PostgreSQL rechazaría el `INSERT` *después* de mover el dinero.

**Ventajas.** Consultas típicas de menos de 1 ms con 1 M de filas (ver la evidencia en el [README](../README.md#10-escalabilidad-y-rendimiento)), escrituras idempotentes y un fallo de persistencia que el cliente puede entender.

**Trade-offs.**

- `OFFSET` cuesta más cuanto más profunda es la página. Por eso se acotó a `page × limit ≤ 10 000` y cada consulta de listado tiene un timeout de 2 s (503 `QUERY_TIMEOUT`).
- `status` y `type` no están indexados: un estado poco frecuente sin `accountId` recorre más índice (≈ 27 ms medidos para `UNKNOWN`).
- Lecturas y escrituras comparten el pool.
- Los tests de integración necesitan Docker (testcontainers).

**En producción.**

- Estado `PENDING` persistido **antes** de llamar al proveedor, con un *outbox* y un proceso de recuperación. Cierra la brecha por completo; aquí no se hizo porque añade un estado, un worker y más superficie de la que pide el reto.
- Paginación por *keyset* (cursor), particionado mensual por `created_at` con retención, réplicas de lectura para `GET` y, si hiciera falta, un pool separado para lecturas.
- Migraciones como un job aparte, no al arrancar (hoy `MIGRATE_ON_START=true` por comodidad).

---

## 6. Presupuesto de tiempos

**Problema.** Cada request tiene varias esperas encadenadas: leer el body, llamar al proveedor (con un posible reintento) y guardar. Si la suma supera el `WriteTimeout` del servidor, puede pasar lo peor: la transacción se ejecuta y se guarda, pero el cliente no recibe la respuesta. Y si supera el tiempo de apagado, un despliegue corta transacciones a la mitad.

**Decisión.** Con los valores por defecto, el peor caso es:

| Fase | Máximo |
|---|---|
| Leer el body (`ReadTimeout`) | 5 s |
| Intento 1 al proveedor (solo se reintenta un error al conectar, acotado a 1 s) | 1 s |
| Backoff con *jitter* | < 75 ms |
| Intento 2 (`PROVIDER_TIMEOUT`) | 3 s |
| Guardar, con sus reintentos (`SaveDeadline`) | 5 s |
| Margen para escribir la respuesta | 0.5 s |
| **Total** | **≈ 14.6 s** |

Se cumple **total < `WriteTimeout` (15 s) < `SHUTDOWN_TIMEOUT` (20 s) < `stop_grace_period` de compose (25 s)**. Para que la cadena no se pueda romper por configuración, `loadConfig` acota las variables en lugar de recalcular la suma: `PROVIDER_TIMEOUT` debe estar entre 1 s (exclusivo; es el timeout de conexión) y 3 s, `PROVIDER_MAX_RETRIES` entre 0 y 1, y `SHUTDOWN_TIMEOUT` debe superar el `WriteTimeout`. Un test unitario comprueba que con los valores máximos el total sigue por debajo de 15 s.

Con `SIGTERM`, el servidor deja de aceptar conexiones, espera a los requests en curso y solo después cierra el pool de PostgreSQL. Un segundo `SIGTERM` mata el proceso.

**Trade-offs.** Los límites son conservadores: un proveedor que tarde 4 s siempre dará `UNKNOWN`. Subir el máximo de `PROVIDER_TIMEOUT` obliga a cambiar el código y a subir también el resto de la cadena; el test lo detecta.

**En producción.** `terminationGracePeriodSeconds` de Kubernetes mayor que `SHUTDOWN_TIMEOUT`, y métricas de latencia del proveedor para ajustar el timeout con datos reales.

---

## Identificadores citados en el código

Los nombres y comentarios de los tests usan identificadores del proceso de desarrollo. Los de requisitos y escenarios (`FR-xx`, `NFR-xx`, `A-xx`, `E-xx`, `P-xx`, `S-xx`) están en [`spec.md`](spec.md). Los demás corresponden a:

| Identificador | Tema | Dónde se explica |
|---|---|---|
| `ADR-0001` | Un `REJECTED` se responde 201 | §3 |
| `ADR-0002` | Dinero como `int64` en centavos | §1 |
| `ADR-0003` | Reintentos seguros y breaker | §4 |
| `ADR-0004` | PostgreSQL como persistencia | §5 |
| `ADR-0005` | Brecha "el proveedor ejecutó y el `INSERT` falló" | §5 |
| `ADR-0006` | Estado `UNKNOWN` y `PERSISTENCE_FAILED` | §4, §5 y [spec §6](spec.md#6-estados-y-cómo-se-interpreta-la-respuesta-del-proveedor) |
| `plan §8` | Resiliencia y presupuesto de tiempos | §4 y §6 |
| `C-01` | Texto que PostgreSQL no puede guardar se rechaza antes de llamar al proveedor | §5 y spec A-11 |
| `H-01`, `M-01` | Profundidad máxima de paginación, timeout de 2 s del listado, `page` enorme → 400 | §5 y [spec §5.2](spec.md#52-get-transactions) |
| `H-02`, `L-01` | Presupuesto de tiempos validado al arrancar; segundo `SIGTERM` | §6 |
| `M-03` | El `transactionId` del proveedor se loguea aunque falle el guardado | §5 y [spec §6.4](spec.md#64-falla-la-persistencia-tras-determinar-el-estado) |
| `M-04` | El `Transport` de `net/http` no debe reenviar el `POST` | §4 |
| `M-05` | El `CHECK` de la tabla dice lo mismo que las transiciones del dominio | §5 |
| `L-05` | `make e2e` corre en un proyecto compose aislado | [README §9](../README.md#9-testing) |
| `T15`, `T17`, `T18` | Tareas del plan: Dockerfile, circuit breaker, evidencia de rendimiento | README |
