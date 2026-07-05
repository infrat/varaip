# httpserver

Prosty serwer HTTP w Node.js serwujący plain text `It works!`.

## Uruchomienie

```bash
node server.js
```

Domyślnie nasłuchuje na `0.0.0.0:8080`. Adres i port można zmienić zmiennymi
środowiskowymi:

```bash
HOST=127.0.0.1 PORT=3000 node server.js
```

## Test

```bash
curl http://localhost:8080
# It works!
```
