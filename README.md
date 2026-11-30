# Transaction Execution API

Servicio que ejecuta transacciones financieras (crédito y débito) contra un proveedor externo, guarda el resultado y permite consultarlo.

| Documento | Para qué |
|---|---|
| Este README | Entender el problema, la solución, cómo ejecutarla y sus límites |
| [`docs/spec.md`](docs/spec.md) | Reglas y comportamiento exacto: estados, matriz del proveedor, escenarios |
| [`docs/technical-decisions.md`](docs/technical-decisions.md) | Por qué se tomó cada decisión técnica y qué cuesta |
| [`api/openapi.yaml`](api/openapi.yaml) | Contrato HTTP formal (OpenAPI 3.1) |

## Contenido

- [Transaction Execution API](#transaction-execution-api)
  - [Contenido](#contenido)
  - [1. Descripción del proyecto](#1-descripción-del-proyecto)
    - [El problema](#el-problema)
    - [Qué hace este servicio](#qué-hace-este-servicio)
    - [Qué hace el proveedor](#qué-hace-el-proveedor)
    - [Alcance](#alcance)
  - [2. Cómo funciona](#2-cómo-funciona)
    - [Qué pasa en cada caso](#qué-pasa-en-cada-caso)
  - [3. Arquitectura](#3-arquitectura)
  - [4. Modelo de estados](#4-modelo-de-estados)
  - [5. Quickstart](#5-quickstart)
    - [Requisitos](#requisitos)
    - [Levantar el sistema](#levantar-el-sistema)
    - [Verificar que está listo](#verificar-que-está-listo)
    - [Apagar](#apagar)
  - [6. Ejemplos de uso](#6-ejemplos-de-uso)
    - [Crédito aprobado](#crédito-aprobado)
    - [Débito rechazado por el proveedor](#débito-rechazado-por-el-proveedor)
    - [Violación de reglas de negocio](#violación-de-reglas-de-negocio)
    - [Timeout del proveedor](#timeout-del-proveedor)
    - [Consulta con filtros](#consulta-con-filtros)
  - [7. Reglas de negocio](#7-reglas-de-negocio)
  - [8. Decisiones técnicas](#8-decisiones-técnicas)
  - [9. Testing](#9-testing)
  - [10. Escalabilidad y rendimiento](#10-escalabilidad-y-rendimiento)
  - [11. Limitaciones y siguientes pasos](#11-limitaciones-y-siguientes-pasos)
    - [Limitaciones de alcance (decisiones conscientes, no defectos)](#limitaciones-de-alcance-decisiones-conscientes-no-defectos)
    - [Limitaciones técnicas conocidas](#limitaciones-técnicas-conocidas)
  - [12. Uso de IA](#12-uso-de-ia)
    - [Metodología SDD — especificar antes de implementar](#metodología-sdd--especificar-antes-de-implementar)
    - [Implementación — Claude Code como pair programmer](#implementación--claude-code-como-pair-programmer)

---

## 1. Descripción del proyecto

### El problema

Un cliente quiere abonar o cargar dinero a una cuenta. Ese movimiento no lo hace nuestro servicio: lo hace un **proveedor externo**, que es quien conoce los saldos y aplica los bloqueos. Nuestro servicio es el intermediario que decide si la operación se puede enviar, la envía, deja constancia de lo que pasó y permite consultarlo después.

La parte difícil no es el caso feliz. Es que el proveedor está al otro lado de una red. A veces no contesta a tiempo, a veces corta la conexión, a veces responde algo que no se puede interpretar. En esos casos el dinero pudo haberse movido o no, y el servicio tiene que dejarlo registrado **sin adivinar** y **sin arriesgarse a mover el dinero dos veces**.

### Qué hace este servicio

- Recibe la solicitud (`POST /transactions`) y valida su formato.
- Aplica las reglas de negocio **antes** de llamar al proveedor: monto mínimo, límite por débito y moneda.
- Envía la transacción al proveedor y clasifica su respuesta, incluidas las fallas de red.
- Persiste el resultado, también cuando el proveedor rechaza o falla, con el saldo que devuelve el proveedor.
- Expone las transacciones guardadas con filtros y paginación (`GET /transactions`).

### Qué hace el proveedor

- Valida y gestiona saldos y bloqueos de la cuenta.
- Decide si aprueba (`APPROVED`) o rechaza (`REJECTED`) y devuelve el saldo resultante.

En este repositorio el proveedor es un **mock** de WireMock que reproduce exactamente el contrato del reto, sin endpoints, campos ni código adicionales.

### Alcance

| Dentro | Fuera |
|---|---|
| Ejecutar, persistir y consultar transacciones | Gestión de cuentas y saldos (es del proveedor) |
| Reglas de negocio previas al proveedor | Autenticación y autorización |
| Timeouts, reintentos seguros y circuit breaker | `Idempotency-Key` propia |
| Mock del proveedor, tests, Docker Compose | Conciliación automática de resultados inciertos |
| | Multi-moneda (solo MXN) |

---

## 2. Cómo funciona

Una transacción pasa por estos pasos, siempre en este orden:

```mermaid
flowchart TD
    C[Cliente] -->|POST /transactions| H[Handler HTTP]
    H --> V{¿Formato válido?}
    V -- No --> E400[400 · no se guarda nada]
    V -- Sí --> R{¿Cumple las reglas<br/>de negocio?}
    R -- No --> E422[422 · no se llama al proveedor<br/>ni se guarda nada]
    R -- Sí --> P[Llamada al proveedor<br/>4 campos, timeout 3 s]
    P --> K[Clasificar el resultado:<br/>EXECUTED · REJECTED · FAILED · UNKNOWN]
    K --> S[(Guardar en PostgreSQL<br/>con reintentos idempotentes)]
    S -- OK --> OK[201 · 502 · 503 · 504<br/>según el estado]
    S -- Falla --> E500[500 PERSISTENCE_FAILED]
```

1. **Formato.** El handler lee el JSON de forma estricta: campos desconocidos, montos con más de 2 decimales o texto que PostgreSQL no podría guardar son un 400.
2. **Reglas de negocio.** Si se viola alguna, se responde 422 con **todas** las violaciones. El proveedor no recibe nada y no se guarda nada.
3. **Proveedor.** Antes de llamarlo se generan el `id` (UUIDv7) y `createdAt`. Se envían solo `accountId`, `type`, `amount` y `currency`; `description` nunca sale del servicio.
4. **Persistencia.** Se guarda el resultado, sea cual sea, incluido el saldo del proveedor como `balanceAfter`.
5. **Respuesta.** La transacción con su estado. En los fallos del proveedor (502/503/504) va dentro de un error `application/problem+json` (RFC 9457) que además dice qué pasó y si es seguro reintentar.

### Qué pasa en cada caso

| Caso | Qué ocurre | Estado guardado | HTTP |
|---|---|---|---|
| **Aprobada** | El proveedor responde 2xx con `APPROVED` válido. Se guardan `providerTransactionId` y `balanceAfter`. | `EXECUTED` | 201 |
| **Rechazada** | El proveedor responde 4xx/5xx con `REJECTED` válido, por ejemplo `INSUFFICIENT_FUNDS`. Es un resultado de negocio, no un error del servicio. | `REJECTED` | 201 |
| **Error de conexión** | No se pudo conectar. Como la petición seguro no salió, se reintenta **una vez**. Si sigue fallando, no se movió dinero y reintentar es seguro. | `FAILED` | 503 |
| **Timeout** | La conexión se abrió, pero el proveedor no respondió en 3 s. Pudo haber ejecutado: **no se reintenta**. | `UNKNOWN` | 504 |
| **Respuesta inválida** | JSON roto, HTML, una redirección, un corte después de enviar, o una contradicción como un 200 con `REJECTED`. No se sabe qué pasó: no se reintenta. | `UNKNOWN` | 502 |
| **Error de persistencia** | El `INSERT` falla también tras 2 reintentos con la misma clave. El cuerpo dice qué estado no se pudo guardar (`transactionStatus`) y que no se debe reintentar automáticamente. Se loguea en `ERROR` para conciliar. | Ninguno | 500 `PERSISTENCE_FAILED` |

La interpretación exacta de cada respuesta posible del proveedor (13 casos, P-01…P-13) está en la [spec §6.3](docs/spec.md#63-matriz-completa).

---

## 3. Arquitectura

Hexagonal ligera: el dominio no depende de nada, la capa de aplicación declara las interfaces que necesita y los adaptadores las implementan.

```mermaid
flowchart LR
    C[Cliente] -->|HTTP| H[adapters/httpapi]
    H --> A[application<br/>Execute · List]
    A --> D[domain<br/>Money · Transaction · Policy]
    A -. ProviderGateway .-> P[adapters/provider]
    A -. TransactionRepository .-> R[adapters/postgres]
    P -->|POST /provider/v1/execute| W[(Proveedor / WireMock)]
    R --> PG[(PostgreSQL)]
```

| Paquete | Responsabilidad |
|---|---|
| `cmd/api` | Arranque: lee y valida la configuración, cablea las piezas, aplica migraciones y hace el apagado ordenado. No contiene lógica de negocio. |
| `internal/domain` | El modelo: `Money` (centavos `int64`), `Transaction` (inmutable, con sus transiciones de estado) y `Policy` (reglas de negocio). Solo importa la stdlib. |
| `internal/application` | Los casos de uso `Execute` y `List`, las interfaces que necesitan (`ProviderGateway`, `TransactionRepository`, `Clock`, `IDGenerator`) y los errores técnicos tipados. Aquí vive el orden del flujo y la política de reintentos del `INSERT`. |
| `internal/adapters/httpapi` | HTTP: handlers, DTOs, decode estricto, middleware (`X-Request-Id`, access log, recover) y el **único** lugar donde un error se convierte en código HTTP. |
| `internal/adapters/provider` | Cliente HTTP del proveedor: timeouts, clasificación de respuestas (P-01…P-13), reintento solo al conectar y circuit breaker. |
| `internal/adapters/postgres` | Repositorio con SQL escrito a mano (`pgx`) y migraciones embebidas (`goose`). |

**Dirección de las dependencias:** `adapters → application → domain`, nunca al revés. El compilador lo garantiza entre paquetes propios (un import al revés sería un ciclo) y un test comprueba que `domain` solo importa la stdlib (`TestDomain_ImportsOnlyStdlib`). Gracias a eso, las garantías importantes del flujo se prueban con fakes escritos a mano, sin red ni base de datos.

Otros directorios: `test/e2e` (pruebas contra el compose), `deploy/wiremock/mappings` (el mock) y `deploy/perf` (seed y `EXPLAIN` de rendimiento).

---

## 4. Modelo de estados

El reto define dos resultados. Este servicio usa cuatro, porque "falló" puede significar dos cosas muy distintas.

| Estado | Qué significa | ¿Se movió dinero? | ¿Qué hace el cliente? | HTTP |
|---|---|---|---|---|
| `EXECUTED` | El proveedor **confirmó** la aprobación | Sí | Nada: es definitivo | 201 |
| `REJECTED` | El proveedor **confirmó** el rechazo | No | Nada: es definitivo | 201 |
| `FAILED` | La petición **seguro no llegó** al proveedor (sin conexión, o breaker abierto) | No | Puede reintentar: es seguro | 503 |
| `UNKNOWN` | **No se sabe** si el proveedor la recibió ni si la ejecutó | Quizá | **No reintentar**: conciliar | 504 / 502 |

**Fallo confirmado frente a resultado incierto.** `FAILED` quiere decir "estoy seguro de que no pasó nada"; solo se usa cuando la conexión no llegó a establecerse o el breaker no dejó salir la petición. `UNKNOWN` quiere decir "no lo sé": la petición salió y no volvió una respuesta confiable. Ante cualquier duda o contradicción el servicio elige `UNKNOWN`. Nunca asume que no hubo ejecución.

**Por qué `UNKNOWN` nunca se reintenta automáticamente.** El contrato del proveedor no tiene *idempotency key*. Si reenviamos una petición que el proveedor ya ejecutó, el proveedor no tiene cómo saber que es la misma y movería el dinero otra vez. El mock lo hace visible: `acc-timeout` **aprueba** la transacción a los 10 s, mientras nuestro cliente deja de esperar a los 3 s. Reintentar ahí duplicaría el crédito. Por eso un `UNKNOWN` se guarda con su `transactionId` y se concilia: `GET /transactions?status=UNKNOWN` los lista.

---

## 5. Quickstart

### Requisitos

- Docker con Docker Compose v2. Es lo único necesario para ejecutar el servicio.
- `curl` para probarlo.
- Solo para desarrollo y tests: Go 1.26+ y `make`.

### Levantar el sistema

```bash
git clone https://github.com/rafaelguzmandev/transaction-execution-api.git
cd transaction-execution-api
docker compose up --build -d --wait
```

`--wait` vuelve cuando los tres servicios están sanos. La API arranca solo después de que PostgreSQL y WireMock pasan su healthcheck, y aplica las migraciones al iniciar. Con `make`, el atajo equivalente es `make up`.

| Servicio | URL local | Qué es |
|---|---|---|
| `api` | http://localhost:8080 | Este servicio |
| `wiremock` | http://localhost:8081 | Mock del proveedor |
| `postgres` | `localhost:5433` | Base `transactions`, usuario y contraseña `app` / `app` (solo desarrollo) |

### Verificar que está listo

```bash
curl -i http://localhost:8080/readyz    # 200: la API responde y llega a PostgreSQL
curl -i http://localhost:8080/healthz   # 200: el proceso está vivo (no consulta dependencias)
```

### Apagar

```bash
docker compose down -v    # o: make down
```

`-v` borra también el volumen de PostgreSQL. Sin `-v` los datos se conservan para la próxima vez.

---

## 6. Ejemplos de uso

Las respuestas siguientes son salidas reales contra el compose, formateadas para leerlas. `id`, `createdAt`, `transactionId` y la cabecera `X-Request-Id` cambian en cada llamada. `txn-789` y `5500.00` son siempre iguales porque el mock responde con el ejemplo del reto.

El mock elige su respuesta según el `accountId`:

| `accountId` | Responde el proveedor | Resultado en la API |
|---|---|---|
| cualquier otro | 200 `APPROVED` | 201 `EXECUTED` |
| `acc-insufficient-funds` | 422 `REJECTED` / `INSUFFICIENT_FUNDS` | 201 `REJECTED` |
| `acc-provider-error` | 500 `REJECTED` / `INTERNAL_ERROR` | 201 `REJECTED` |
| `acc-timeout` | 200 `APPROVED` tras 10 s | 504 `UNKNOWN` a los 3 s |

### Crédito aprobado

```bash
curl -s -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-123456","type":"CREDIT","amount":1500.00,"currency":"MXN","description":"Transferencia recibida"}'
```

**201 Created**

```json
{
  "id": "01a22acf-476e-7e20-aa86-d6d6ea507e51",
  "accountId": "acc-123456",
  "type": "CREDIT",
  "amount": 1500.00,
  "currency": "MXN",
  "description": "Transferencia recibida",
  "status": "EXECUTED",
  "providerTransactionId": "txn-789",
  "balanceAfter": 5500.00,
  "createdAt": "2026-11-30T04:55:57.038926Z"
}
```

### Débito rechazado por el proveedor

```bash
curl -s -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-insufficient-funds","type":"DEBIT","amount":500.00,"currency":"MXN"}'
```

**201 Created**: la transacción existe y quedó registrada; el estado dice que no se ejecutó.

```json
{
  "id": "01a22acf-4792-7814-947b-13ad656abebf",
  "accountId": "acc-insufficient-funds",
  "type": "DEBIT",
  "amount": 500.00,
  "currency": "MXN",
  "description": null,
  "status": "REJECTED",
  "providerTransactionId": null,
  "balanceAfter": null,
  "failureCode": "INSUFFICIENT_FUNDS",
  "failureMessage": "The account does not have enough balance to complete the transaction",
  "createdAt": "2026-11-30T04:55:57.07453Z"
}
```

### Violación de reglas de negocio

Monto igual al mínimo y moneda no soportada a la vez:

```bash
curl -s -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-123456","type":"CREDIT","amount":1.00,"currency":"USD"}'
```

**422 Unprocessable Entity**: se listan todas las violaciones; el proveedor no se llamó y no se guardó nada.

```json
{
  "type": "/problems/business-rule-violation",
  "title": "Business rule violation",
  "status": 422,
  "detail": "The transaction does not satisfy one or more business rules.",
  "errors": [
    { "code": "AMOUNT_BELOW_MINIMUM", "field": "amount", "message": "amount must be greater than 1.00" },
    { "code": "UNSUPPORTED_CURRENCY", "field": "currency", "message": "only MXN is supported" }
  ]
}
```

Un `DEBIT` de `10000.01` responde igual, con `DEBIT_LIMIT_EXCEEDED` (`amount must not exceed 10000.00 for DEBIT`).

### Timeout del proveedor

```bash
curl -s -i -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-timeout","type":"CREDIT","amount":100.00,"currency":"MXN"}'
```

**504 Gateway Timeout**, a los 3 s:

```json
{
  "type": "/problems/provider-timeout",
  "title": "Provider timeout",
  "status": 504,
  "detail": "The provider did not respond in time and may have executed the transaction. Do not retry automatically; it requires reconciliation.",
  "code": "PROVIDER_TIMEOUT",
  "transactionId": "01a22b2d-7940-7187-a9f3-8db07a047618",
  "transaction": {
    "id": "01a22b2d-7940-7187-a9f3-8db07a047618",
    "accountId": "acc-timeout",
    "type": "CREDIT",
    "amount": 100.00,
    "currency": "MXN",
    "description": null,
    "status": "UNKNOWN",
    "providerTransactionId": null,
    "balanceAfter": null,
    "failureCode": "PROVIDER_TIMEOUT",
    "failureMessage": "The provider did not respond in time and may have executed the transaction.",
    "createdAt": "2026-11-30T06:38:50.1761Z"
  }
}
```

El error incluye la transacción tal como quedó guardada (`UNKNOWN`), y el proveedor recibió una sola petición.

### Consulta con filtros

```bash
curl -s 'http://localhost:8080/transactions?accountId=acc-123456&status=EXECUTED&type=CREDIT&page=1&limit=10'
```

**200 OK** (con una sola transacción en la base que cumpla los filtros):

```json
{
  "data": [
    {
      "id": "01a22acf-476e-7e20-aa86-d6d6ea507e51",
      "accountId": "acc-123456",
      "type": "CREDIT",
      "amount": 1500.00,
      "currency": "MXN",
      "description": "Transferencia recibida",
      "status": "EXECUTED",
      "providerTransactionId": "txn-789",
      "balanceAfter": 5500.00,
      "createdAt": "2026-11-30T04:55:57.038926Z"
    }
  ],
  "page": 1,
  "limit": 10,
  "hasNext": false
}
```

Los filtros (`accountId`, `status`, `type`) son opcionales y combinables. El orden es `createdAt` descendente, con `id` como desempate. `limit` va de 1 a 100 (por defecto 20) y solo se pueden recorrer las primeras 10,000 filas de cada listado (`page × limit ≤ 10 000`): `page=101&limit=100` responde 400. Para los resultados pendientes de conciliar: `GET /transactions?status=UNKNOWN`.

> **Circuit breaker en demos.** `acc-timeout` y `acc-provider-error` cuentan como fallos del proveedor. Cinco seguidos abren el breaker durante 30 s para **todas** las cuentas, y cualquier `POST` responde 503 `FAILED` con `Retry-After`. Espera 30 s o reinicia la API con `docker compose restart api`.

---

## 7. Reglas de negocio

Se evalúan **en nuestro servicio, antes de llamar al proveedor**. Si se viola alguna: 0 llamadas al proveedor, nada guardado y un 422 con todas las violaciones.

| Regla | Código | Frontera |
|---|---|---|
| **Monto mínimo**: mayor a 1.00 | `AMOUNT_BELOW_MINIMUM` | `1.00` se rechaza; `1.01` se acepta. Cero y negativos se rechazan. |
| **Límite DEBIT**: no puede exceder 10,000.00 por operación. `CREDIT` no tiene límite. | `DEBIT_LIMIT_EXCEEDED` | `10000.00` se acepta; `10000.01` se rechaza. |
| **Moneda**: solo `MXN` | `UNSUPPORTED_CURRENCY` | Comparación exacta: `mxn`, `USD` y `EUR` se rechazan. |

**Precisión monetaria.** Los montos se manejan como centavos en un `int64`, nunca como `float64`. `amount` debe ser un número JSON con a lo sumo 2 decimales y sin exponente: `10.001`, `10.000`, `"1500.00"` (string) y `1e3` son errores de **formato** (400), no de negocio. Las respuestas siempre llevan 2 decimales (`1500.00`).

---

## 8. Decisiones técnicas

Resumen de las decisiones con más impacto. El razonamiento completo, con alternativas y trade-offs, está en [`docs/technical-decisions.md`](docs/technical-decisions.md).

- **Dinero como `int64` en centavos.** Aritmética exacta y barata. El JSON se parsea desde su texto, así que un monto nunca pasa por `float64`, ni al entrar ni al leer el `balance` del proveedor.
- **PostgreSQL con `pgx` y SQL explícito.** Es un registro financiero: ACID, índices compuestos que cubren exactamente las consultas y un camino de escalado conocido. Con dos consultas, un ORM solo escondería el SQL que hay que poder medir.
- **Separación de capas.** El dominio no conoce HTTP ni SQL; las interfaces las define quien las usa (`application`). El orden del flujo y la regla "violación ⇒ 0 llamadas al proveedor" se prueban sin infraestructura.
- **Integración del proveedor.** Un `REJECTED` es un resultado de negocio (201), no un error. Los errores técnicos están tipados y cada respuesta posible tiene una fila en la matriz P-01…P-13. El cliente no sigue redirecciones y lee el cuerpo de forma tolerante, hasta 64 KiB.
- **Timeouts y reintentos.** 1 s para conectar y 3 s por intento. Un solo reintento, y solo si la conexión no llegó a establecerse. Nunca tras un timeout, un 5xx o un corte. Circuit breaker con `gobreaker`: los 4xx no cuentan como fallo, porque un "fondos insuficientes" viene de un proveedor sano. `PROVIDER_TIMEOUT` está acotado a 3 s para que el peor caso de un request quepa siempre en el `WriteTimeout` del servidor, y el apagado ordenado espera más que ese `WriteTimeout`.
- **Manejo de la incertidumbre.** `FAILED` y `UNKNOWN` separan "seguro que no" de "no se sabe". El `id` se genera antes de llamar al proveedor y el `INSERT` se reintenta con la misma clave, así que es idempotente. La llamada y el guardado no se cancelan si el cliente se desconecta. Si aun así no se puede guardar, un 500 `PERSISTENCE_FAILED` explícito dice qué pasó.

**Extensiones sobre el reto.** No están en el enunciado y se agregaron a propósito, sin contradecir el contrato original:

- Los estados `FAILED` y `UNKNOWN`, y los campos `failureCode` y `failureMessage`.
- Errores RFC 9457 con `transactionId` (y la transacción persistida en 502/503/504), y el 500 `PERSISTENCE_FAILED`.
- `/healthz` y `/readyz`.
- El sobre `{data, page, limit, hasNext}` en `GET /transactions`.
- La cabecera `X-Request-Id` en todas las respuestas.
- El circuit breaker.
- La cota de profundidad de paginación, con un timeout de 2 s por consulta (503 `QUERY_TIMEOUT`).

La lista completa está en la [spec §9](docs/spec.md#9-extensiones-sobre-el-reto).

---

## 9. Testing

| Nivel | Comando | Qué cubre | ¿Docker? |
|---|---|---|---|
| **Unitarios** | `make test` | Dominio (`Money`, `Transaction`, `Policy` con fronteras), casos de uso con fakes a mano, cliente del proveedor con `httptest` (cada fila P-01…P-13, body de exactamente 4 campos, sin redirecciones, breaker) y adaptador HTTP (contrato JSON, códigos, `problem+json`). Siempre con `-race`. | No |
| **Integración** | `make test-integration` | Repositorio contra un PostgreSQL real (testcontainers): round-trip de los 4 estados, `CHECK`, filtros, paginación, orden, cancelación de consultas por timeout. También el arranque completo de `cmd/api`. | Sí |
| **E2E** | `make e2e` | La API real del compose contra WireMock: S-01, S-02, S-04 y S-08. Comprueba el HTTP, el JSON exacto, la fila persistida vista desde `GET` y las llamadas al proveedor contadas en el journal de WireMock (0 ante una violación; 1 y sin reintento en el timeout). Corre en un proyecto compose aislado (puertos 28080/28081) y no toca el stack de desarrollo. | Sí |
| **Fuzz** | `make fuzz` | El parser de `Money` (30 s por defecto; `FUZZTIME=2m make fuzz` para más). | No |

Otros comandos:

- `make check`: formato, `go vet`, `golangci-lint`, tests unitarios y `govulncheck`. Es lo que corre CI (GitHub Actions).
- `make cover`: cobertura de los tests unitarios.
- `make help`: lista de todos los targets.

Solo se usa la librería estándar para probar: sin testify ni frameworks de mocks. El proveedor falso **cuenta llamadas y guarda el body recibido**, y el reloj y el generador de IDs son fijos para que los tests sean deterministas.

**Trazabilidad.** Los requisitos FR-01…FR-13 (salvo FR-12, que es la lista de entregables), las filas P-01…P-13 y los escenarios S-01…S-25 de la [spec](docs/spec.md) aparecen en el nombre de algún test o subtest:

```bash
go test ./... -run FR03 -v   # monto mínimo
go test ./... -run S06 -v    # circuit breaker abierto
```

**Cobertura** (salida real de `make cover`, solo tests unitarios):

| Paquete | Cobertura |
|---|---|
| `internal/domain` | 100.0 % |
| `internal/application` | 93.7 % |
| `internal/adapters/provider` | 96.9 % |
| `internal/adapters/httpapi` | 96.1 % |
| `cmd/api` | 71.9 % |
| **Total** | **83.3 %** |

El total no incluye el repositorio de PostgreSQL ni el arranque completo de `cmd/api`, que se prueban en `make test-integration`.

---

## 10. Escalabilidad y rendimiento

El reto habla de millones de transacciones al día. Como orden de magnitud: 5 M/día son ≈ 58 rps de promedio y ≈ 580 rps en un pico de 10×; 20 M/día, ≈ 231 y ≈ 2,300 rps. Cada `POST` es una llamada al proveedor y un `INSERT`. El cuello de botella esperable es el proveedor (su latencia y sus límites), no la base de datos.

**Qué está hecho:**

- **Servicio stateless.** No guarda nada en memoria entre requests: escala con más réplicas detrás de un balanceador. El breaker es por réplica.
- **Índices alineados con las consultas.** `(account_id, created_at DESC, id DESC)` para filtrar por cuenta y `(created_at DESC, id DESC)` para el listado general. El `ORDER BY` se resuelve con el orden del índice, sin ordenar en memoria.
- **Connection pooling.** `pgxpool`, con tamaño configurable (`DB_MAX_CONNS`, 20 por defecto) y 1 s máximo para abrir cada conexión.
- **Paginación sin `COUNT(*)`.** Se piden `limit + 1` filas para saber si hay página siguiente. `limit` está acotado a 100, la profundidad a 10,000 filas y cada consulta a 2 s.

**Evidencia con 1 M de filas.** `make seed` siembra 1,000,000 de transacciones sintéticas: 95 % `EXECUTED`, 4 % `REJECTED`, 0.5 % `UNKNOWN` y 0.5 % `FAILED`, en 10,000 cuentas con actividad sesgada y a lo largo de 180 días. `make explain` ejecuta `EXPLAIN (ANALYZE, BUFFERS)` del SQL exacto del repositorio. Para reproducirlo: `make up && make seed && make explain`. Ojo: `make seed` hace `TRUNCATE` de la tabla.

Resultados de una ejecución (PostgreSQL 17 del compose con su configuración por defecto, en un portátil con WSL2; `LIMIT 21` es `limit=20` + 1):

| Consulta (`GET /transactions?…`) | Plan | Filas descartadas | Tiempo |
|---|---|---|---|
| `accountId` típica (~70 filas) | Index Scan `idx_tx_account_created` | 0 | 0.237 ms |
| `accountId` más activa (~10 k filas) | Index Scan `idx_tx_account_created` | 0 | 0.218 ms |
| `status=EXECUTED` | Index Scan `idx_tx_created` + Filter | 2 | 0.202 ms |
| `status=UNKNOWN` (0.5 %) | Index Scan `idx_tx_created` + Filter | 4,971 | 27.211 ms |
| Listado general | Index Scan `idx_tx_created` | 0 | 0.051 ms |
| `accountId` + `status` + `type` | Index Scan `idx_tx_account_created` + Filter | 14 | 0.071 ms |
| `status=UNKNOWN&type=CREDIT` (0.2 %) | Index Scan `idx_tx_created` + Filter | 8,258 | 15.601 ms |
| `status=UNKNOWN`, `page=200` | Parallel Seq Scan + Sort | 331,640 × 3 | 38.613 ms |

**Qué demuestra.** Las consultas típicas usan el índice en el orden pedido y se detienen en `limit + 1` filas: menos de 1 ms con 1 M de filas, tenga la cuenta 70 o 10,000 transacciones. El caso caro es un `status` poco frecuente sin `accountId`: recorre el índice por fecha descartando filas, y cuesta más cuanto más raro es el estado (decenas de ms).

Una medición aparte del costo de `OFFSET` motivó la cota de profundidad. Sin cota, la última página del listado general tardaba 750–860 ms y seguía creciendo con la tabla. Con `page × limit ≤ 10 000`, la página más profunda permitida de las consultas que recorren el índice tarda ≤ 25 ms.

**Qué no demuestra.**

- Es una sola máquina, sin escrituras concurrentes, con la caché parcialmente caliente y datos sintéticos. Los tiempos absolutos varían entre ejecuciones; lo comparable es la forma de los planes y las filas leídas.
- **No se hizo prueba de carga HTTP**: no hay cifras de throughput ni de latencia de extremo a extremo.

---

## 11. Limitaciones y siguientes pasos

### Limitaciones de alcance (decisiones conscientes, no defectos)

- **Sin `Idempotency-Key`.** Si un cliente repite un `POST`, se crea otra transacción. El siguiente paso es una cabecera `Idempotency-Key` con un índice único. Esa cabecera sería de nuestro API y **no** debe reenviarse al proveedor: con ella, `net/http` reenvía por su cuenta un `POST` cuya conexión se cortó después de enviarlo (Go 1.26, `shouldRetryRequest`). Un test fija que hoy, sin esa cabecera, no lo reenvía (`TestClient_M04_NFR02_TransportNeverResendsAnUncertainPOST`).
- **Sin conciliación automática.** Los `UNKNOWN` se revisan a mano con `GET /transactions?status=UNKNOWN`. Automatizarlo requiere que el proveedor ofrezca una consulta por ID, que su contrato actual no tiene. Con eso: un proceso de conciliación y un índice parcial `WHERE status = 'UNKNOWN'`.
- **Brecha residual entre proveedor y persistencia.** Si el proveedor ejecuta y el `INSERT` falla también tras sus reintentos, el dinero se movió y no hay fila. Está mitigada: el `INSERT` es idempotente, la desconexión del cliente no lo cancela y el 500 `PERSISTENCE_FAILED` le dice al cliente qué pasó. Pero no está cerrada.
- **Evolución con `PENDING` y outbox.** La forma de cerrar esa brecha es guardar la transacción como `PENDING` **antes** de llamar al proveedor y resolverla después, con un *outbox* y un proceso de recuperación para las que queden a medias. No se hizo porque añade un estado, un worker y más superficie de la que pide el reto.
- **Autenticación, autorización, rate limiting, métricas y trazas** (OpenTelemetry) no están implementados. Los logs JSON con `request_id`, `transaction_id` y `provider_transaction_id` son la única observabilidad.

### Limitaciones técnicas conocidas

- **Estados poco frecuentes sin `accountId`.** Hoy cuestan decenas de ms con 1 M de filas (§10) y crecen con la tabla. Siguiente paso: un índice parcial, medido antes de adoptarlo porque encarece cada `INSERT`.
- **`OFFSET` y profundidad acotada.** Más allá de 10,000 filas no se puede paginar: hay que filtrar, por ejemplo por `accountId`. Siguiente paso: paginación por *keyset* (un cursor en lugar de `page`), que cambia el contrato.
- **Un pool para lecturas y escrituras.** El timeout y la cota de los `GET` limitan cuánto ocupa cada conexión, pero no reservan conexiones para el `INSERT` de un `POST` ya ejecutado. Si hiciera falta, un pool aparte para lecturas.
- **Filas `FAILED` con el breaker abierto.** Se guarda una por request, por trazabilidad. A 580 rps son unas 17 mil filas en 30 s. Se aceptó.
- **Montos muy grandes.** `CREDIT` no tiene límite (regla del reto) y se acepta hasta el máximo de `int64` en centavos. Por encima de 2^53 centavos, un proveedor que lea el JSON como `double` perdería precisión.
- **Migraciones al arrancar.** `MIGRATE_ON_START=true` es cómodo para el reto. En producción se correrían como un job aparte antes del despliegue.
- **Escala futura.** Particionado mensual por `created_at` con retención, réplicas de lectura para `GET` y un límite de concurrencia (*bulkhead*) hacia el proveedor.

---

## 12. Uso de IA

El objetivo fue evitar comenzar directamente con la implementación. Primero establecí qué debía construir el sistema, cuáles eran sus restricciones y cómo verificar que cada requisito estuviera satisfecho.

### Metodología SDD — especificar antes de implementar

Utilicé Claude para analizar el enunciado y convertirlo en una especificación estructurada. El proceso contempló:

- **Definición de requisitos:** identificación de reglas de negocio, restricciones técnicas, escenarios de aceptación y comportamiento esperado ante errores.
- **Especificación y contratos:** documentación del alcance funcional, los flujos de ejecución, la matriz de respuestas del proveedor externo y el contrato HTTP mediante OpenAPI.
- **Decisiones de arquitectura:** evaluación y registro de decisiones sobre arquitectura hexagonal, persistencia, manejo de dinero, estados de las transacciones, timeouts y políticas de reintentos.
- **Planificación:** descomposición del trabajo en fases y tareas pequeñas, con dependencias y criterios de aceptación para mantener la trazabilidad entre los requisitos y su implementación.

### Implementación — Claude Code como pair programmer

Utilicé Claude Code dentro del repositorio para trabajar de manera incremental, una tarea a la vez. Cada tarea se implementó siguiendo un ciclo TDD:

1. Revisar la especificación, las decisiones aplicables y los criterios de aceptación.
2. Escribir primero las pruebas y comprobar que fallaran.
3. Implementar el comportamiento necesario para hacerlas pasar.
4. Refactorizar y ejecutar las pruebas y verificaciones correspondientes.
5. Revisar los cambios antes de avanzar a la siguiente tarea.

Claude Code participó en la generación del código de producción, pruebas unitarias y de integración, migraciones, infraestructura de desarrollo, configuración de CI, Docker, WireMock, OpenAPI y documentación. También se utilizó para ejecutar los controles de calidad (make check y las pruebas de integración y E2E cuando correspondía), así como para diagnosticar y corregir problemas.

Las herramientas de IA apoyaron el análisis, la generación de código y la revisión, pero no determinaron autónomamente el alcance ni las decisiones finales. La definición de requisitos, selección del stack, decisiones de arquitectura, aceptación de cambios y control del avance estuvieron bajo mi responsabilidad. Claude Code no realizó commits sin mi aprobación explícita.

El resultado es una implementación que revisé y puedo explicar, incluyendo sus decisiones de diseño, comportamiento ante fallos, compromisos técnicos y limitaciones conocidas.

**Autor:** Rafael Guzman