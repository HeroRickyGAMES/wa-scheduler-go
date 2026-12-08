# WA Scheduler Go

Agendador de mensagens WhatsApp em Go usando a biblioteca [whatsmeow](https://github.com/mau-f/whatsmeow). Envia mensagens de texto e mídia (imagens) para grupos/contatos em horários programados, com suporte a múltiplos fusos horários e persistência de estado.

## Funcionalidades

- 📅 **Agendamento por horário** — Múltiplos horários por dia com timezone configurável
- 📱 **Mensagens de texto e mídia** — Suporte a imagens com legenda
- 👥 **Múltiplos destinatários** — Grupos e contatos individuais
- 🔄 **Reenvio automático** — Janela de envio configurável (padrão 10 min) com até 3 tentativas
- 💾 **Persistência de estado** — Evita reenvios duplicados no mesmo dia
- 🌐 **API HTTP** — Endpoints para status, QR code, recarregar agendamentos, envio manual
- 📱 **Pareamento via QR Code** — Interface web para escanear o QR

## Pré-requisitos

- Go 1.21+
- Conta WhatsApp (para pareamento inicial)

## Instalação

```bash
# Clone o repositório
git clone https://github.com/HeroRickyGAMES/wa-scheduler-go.git
cd wa-scheduler-go

# Baixe as dependências
go mod download

# Compile
go build -o wa-scheduler-go .
```

## Configuração

Toda configuração é feita via **variáveis de ambiente**:

| Variável | Padrão | Descrição |
|----------|--------|-----------|
| `WA_DB` | `data/whatsmeow.db` | Caminho do banco SQLite do whatsmeow |
| `SCHEDULES_FILE` | `messages.txt` | Arquivo de agendamentos |
| `STATE_FILE` | `data/state.json` | Arquivo de estado (envios realizados) |
| `WA_TIMEZONE` / `TZ` | `America/Sao_Paulo` | Timezone padrão |
| `LISTEN_ADDR` | `0.0.0.0:8093` | Endereço da API HTTP |
| `API_TOKEN` | *(vazio)* | Token Bearer para endpoints protegidos (`/send`, `/reload`) |
| `SEND_WINDOW` | `10m` | Janela de envio após o horário agendado |

### Exemplo de `.env`

```bash
WA_DB=data/whatsmeow.db
SCHEDULES_FILE=messages.txt
STATE_FILE=data/state.json
WA_TIMEZONE=America/Sao_Paulo
LISTEN_ADDR=0.0.0.0:8093
API_TOKEN=seu-token-secreto-aqui
SEND_WINDOW=10m
```

## Formato do Arquivo de Agendamentos (`messages.txt`)

```text
=== HH:MM [TIMEZONE]
TO: jid1@g.us, jid2@s.whatsapp.net
MEDIA: media/imagem.jpg          # opcional
---
Texto da mensagem.
Pode ter múltiplas linhas.
Links funcionam normalmente.
https://exemplo.com
```

**Campos:**
- `=== HH:MM` — Horário (obrigatório). Timezone opcional (ex: `America/Sao_Paulo`, `UTC`)
- `TO:` — Lista de destinatários (JIDs), separados por vírgula, ponto e vírgula ou espaço
- `MEDIA:` — Caminho relativo à imagem (opcional)
- `---` — Separador: tudo após isso é o corpo da mensagem

### Exemplo real (veja `messages.txt.example`)

```text
=== 12:00 America/Sao_Paulo
TO: 120363387831659770@g.us, 120363409726197701@g.us
MEDIA: media/promo.jpg
---
Olá! Promoção especial hoje! 🎉

Confira: https://meusite.com/promo

=== 18:30
TO: 5511999999999@s.whatsapp.net
---
Lembrete: reunião às 19h.
```

> ⚠️ **Importante**: Não commite o `messages.txt` real (contém JIDs de grupos). Use `messages.txt.example` como modelo e crie seu próprio `messages.txt` localmente.

## Uso

### 1. Primeira execução (pareamento)

```bash
./wa-scheduler-go
```

Acesse `http://<IP>:8093/qr` no navegador e escaneie o QR Code com o WhatsApp do celular.

### 2. Execução normal

```bash
./wa-scheduler-go
```

O scheduler roda em background verificando a cada 20 segundos.

### 3. Como serviço systemd (Linux)

```ini
# /etc/systemd/system/wa-scheduler.service
[Unit]
Description=WhatsApp Scheduler
After=network.target

[Service]
Type=simple
User=seu-usuario
WorkingDirectory=/caminho/para/wa-scheduler-go
EnvironmentFile=/caminho/para/wa-scheduler-go/.env
ExecStart=/caminho/para/wa-scheduler-go/wa-scheduler-go
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now wa-scheduler
```

## API HTTP

Todos os endpoints (exceto `/health`, `/qr`) requerem header `Authorization: Bearer <API_TOKEN>` se `API_TOKEN` estiver configurado.

| Endpoint | Método | Descrição |
|----------|--------|-----------|
| `/health` | GET | Health check |
| `/status` | GET | Status da conexão, QR, agendamentos |
| `/qr` | GET | Imagem PNG do QR Code (se não pareado) |
| `/schedules` | GET | Lista de agendamentos carregados |
| `/groups` | GET | Grupos conectados (requer WhatsApp online) |
| `/reload` | POST | Recarrega `messages.txt` sem reiniciar |
| `/send` | POST | Envio manual imediato |

### Exemplos

**Recarregar agendamentos:**
```bash
curl -X POST http://localhost:8093/reload \
  -H "Authorization: Bearer seu-token"
```

**Envio manual:**
```bash
curl -X POST http://localhost:8093/send \
  -H "Authorization: Bearer seu-token" \
  -H "Content-Type: application/json" \
  -d '{
    "to": ["120363387831659770@g.us"],
    "text": "Mensagem de teste!",
    "media": "media/imagem.jpg"
  }'
```

## Como Obter JIDs de Grupos

1. Conecte o WhatsApp
2. Acesse `GET /groups` — retorna lista com `jid` e `name`
3. Use o `jid` no campo `TO:` do `messages.txt`

Ou no WhatsApp Web: abra o grupo → URL contém o JID.

## Estrutura do Projeto

```
.
├── main.go           # Entry point, config, HTTP API, scheduler loop
├── messages.go       # Parsing de messages.txt, estado, envio WhatsApp
├── scheduler.go      # Lógica de verificação de horários
├── messages.txt      # Seus agendamentos (NÃO COMMITAR - gitignored)
├── messages.txt.example  # Template de exemplo
├── go.mod / go.sum   # Dependências
├── data/             # Banco SQLite + state.json (gitignored)
├── media/            # Imagens para envio (gitignored)
└── .gitignore
```

## Fluxo de Envio

1. Scheduler roda a cada 20s
2. Para cada agendamento, verifica se `now` está dentro da janela (`horário` até `horário + SEND_WINDOW`)
3. Gera chave única: `SHA1(horário|destinatários|mídia|texto)[:12] + "|" + data + "|" + jid`
4. Se chave não existe em `state.json` e tentativas < 3 → envia
5. Marca como enviado no state (persiste em `data/state.json`)

## Troubleshooting

**QR Code não aparece / expira rápido:**
- Acesse `/qr` logo após iniciar
- QR expira em ~20s, novo é gerado automaticamente

**Mensagem não enviada no horário:**
- Verifique logs: `[scheduler] WhatsApp desconectado` → aguarda reconexão
- Verifique `SEND_WINDOW` — janela padrão é 10 min
- Verifique `state.json` — se já constar como enviado, não reenvia

**Reenviar mensagem de hoje:**
```bash
# Remova a entrada do dia do state.json para a chave do horário
# Ou use POST /send manualmente
```

**Mídia não carrega:**
- Caminho em `MEDIA:` é relativo à pasta do `messages.txt` ou absoluto
- Formatos suportados: JPEG, PNG (via `mime.TypeByExtension`)

## Licença

MIT — Use livremente.