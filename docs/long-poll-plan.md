# Plan: Long-poll för HTTP PICKUP

Status 2026-12-24: servern driftsatt på rostock med long-poll avstängt.
Övervakningen kör på beziers med vanlig polling på båda vägarna.

- Moustique 2.1.13 (0c2b3ab): long-poll i servern, avstängt som standard
  (`server.long_poll_max_wait: 0`). Täcks av `longpoll_test.go` (`go test -race`).
- Go-klienten (e4aea9a): `PickupWait(ctx, wait)` (opt-in) och `Stats()`.
  `Pickup()` är oförändrad.
- SceneryGo 1.61.0 (84189ba): LONG_POLL_MONITOR med egen long-poll-testklient,
  påslagen på beziers.
- Inga skarpa klienter använder long-poll än: MESSAGE_POLLER, Sitoor och
  Jollan (steg 3) väntar tills övervakningen har gått några dagar.
- Avvikelser från planen nedan:
  - STATS-nycklarna ligger nästlade under `long_poll`
    (`long_poll.write_errors`, `long_poll.lost_messages` m.fl.), inte
    `long_poll_write_errors`.
  - Övervakningen mäter bara HTTP-vägen. MQTT-jämförelsen är uppskjuten.

## Åtgärdslista efter Astras kodgranskning 2026-12-24

Granskade commits: `0c2b3ab`, `e4aea9a` och `84189ba`. Punkterna nedan
gäller HTTP-piloten, inte byte av transport för skarpa klienter.

Åtgärdat 2026-12-24, inte driftsatt:
- Moustique 2.1.14 (`b586ea5`): punkt 2, 6 och 8.
- Go-klienten (`5a087be`): punkt 4 och nya `RenewSubscriptions` för punkt 3 och 5.
- SceneryGo 1.61.1 (`cb43201`): punkt 1, 3, 5 och 7.
Varje nytt test fallerar mot koden före åtgärden.

### Måste åtgärdas före aktivering på rostock

- [x] **1. Registrera testmeddelandet innan det kan levereras.**
  I SceneryGo `services/longpollmonitor/service.go` (`publishCanary`) ska
  båda vägarnas `outstanding` få löpnummer och sändtid under `s.mu` före
  `Publish`. Släpp låset före nätanropet. I dag kan `handleCanary` annars
  ignorera en snabb leverans och senare rapportera en falsk förlust.
  Vid publiceringsfel: ta bort kvarvarande poster för löpnumret, räkna
  publiceringsfelet separat och hantera redan mottagna svar konsekvent.
  **Test:** låt en fejkad `Publish` anropa mottagaren innan den returnerar.
  Kontrollera att leveransen räknas exakt en gång och inte ger Problem efter
  två minuter. Prova även publiceringsfel med och utan tidig leverans.
- [x] **2. Lämna kön orörd vid känt avbrott.**
  I Moustique `longpoll.go` (`PickupWait`) kan `select` välja signalen
  eller timern trots att `done` eller `ctx.Done()` också är redo. Avbrottet
  kan också komma medan anropet väntar på `b.mu`. Kontrollera avbrott
  icke-blockerande under låset direkt före köuttag, även på direktvägarna
  för positiv `wait`. Behåll identitetskontrollen och frigör varje reserverad
  plats exakt en gång. Vid avbrott får varken kö, systemmarkör eller
  engångsbegäran om återprenumeration förbrukas.
  **Test:** håll `b.mu`, köa och signalera, stäng `done` innan låset släpps.
  Prova även avbruten kontext och redan köat meddelande. Nästa PICKUP ska
  få meddelandet exakt en gång, utan läckta väntare. Detta skyddar inte
  mot avbrott som blir kända först efter köuttaget.

### Övriga rekommenderade åtgärder

- [x] **3. Undvik dubbla callbacks vid prenumerationsfel.** Go-klientens
  `Subscribe` registrerar callback före nätanropet. Låt inte monitorns
  `subscribeLongPoll` lägga till samma callback vid varje nytt försök.
  Bevara stöd för flera avsiktliga prenumeranter. Testa två misslyckade
  försök följda av ett lyckat: en leverans ska ge noll dubbletter.
- [x] **4. Kör inte callbacks under klientlåset.** I `clients/go/moustique/client.go`
  (`PickupWait`), kopiera aktuella callbacks under `c.mu`, släpp låset och
  anropa dem sedan. Testa en callback som själv anropar `Subscribe` utan
  att låsa sig. Behåll leveransordningen inom ett topic.
- [x] **5. Återställ testklientens prenumeration även efter misslyckad
  engångssignal.** Lägg till periodisk återprenumeration för testklienten,
  samordnad med `PickupWait` så att bara en återprenumeration kör åt gången.
  Avsluta vid stopp. Testa att leveransen återupptas utan omstart eller ny
  serversignal när första återprenumerationen misslyckas.
- [x] **6. Räkna skrivfel även vid direkt leverans.** I `server.go`
  (`handleLongPollPickup`) missar villkoret `waited > 0` redan köade
  meddelanden. Testa misslyckad skrivning både direkt och efter väntan:
  `long_poll.write_errors` ska öka en gång och `long_poll.lost_messages`
  med antalet meddelanden. Tomma svar ska inte ge förlustlarm.
- [x] **7. Begränsa monitorns historik.** Rensa `lostSeqs` och `received`
  utifrån ett fast fönster av skickade löpnummer, även när inga svar kommer.
  Testa ett avbrott längre än fönstret. Rensning får inte påverka
  totalräknarna eller stänga Problem. Endast kvittering stänger ett Problem.
- [x] **8. Skydda `broker.serveTime`.** Den befintliga uppdateringen i
  `server.go` (`handleRequest`) saknar lås. Synkronisera läsning och skrivning
  med `b.mu` och fortsätt dra av väntetiden. Testa parallella HTTP-anrop
  och STATS genom `handleRequest` med `-race`; TCP-testet som anropar
  `handlePickup` direkt passerar inte den här koden.

### Kontroll före aktivering

Kör `go test -race .` i Moustique, `go test -race ./moustique` i
`Moustique/clients/go` och `go test -race ./services/longpollmonitor` i
SceneryGo med den uppdaterade klientversionen. Uppdatera respektive
`main.go` vid kodändringar. Driftsätt rättningarna efter godkännande och
kontrollera baslinjen på `/mushroom/status/longpoll_monitor/beziers/node`
och `/mushroom/status/longpoll_monitor/beziers/longpoll` (gemener).
Först därefter: aktivera `server.long_poll_max_wait: 25s` efter godkännande.
Endast testklienten ska använda `wait` under piloten.

## Bakgrund

- HTTP-klienter hämtar meddelanden med `POST /PICKUP`. Servern svarar direkt,
  oftast tomt. Vid regelbunden polling och jämnt fördelade ankomster är
  väntan i snitt halva intervallet, utöver nät- och behandlingstid.
- SceneryGo har 100 ms som standard (`moustique.poll_interval`, MESSAGE_POLLER).
  Derby och beziers har 200 ms i profilerna, alltså upp till 5 anrop/s per nod.
  Sitoor har dessutom en egen loop var 2 s om chatt är aktiverad.
- Jollan (moustique-ntfy-sailfish) pollar adaptivt: 10 s när den är vaken eller laddar,
  300 s annars (iphb/BackgroundActivity).
- MQTT finns redan i servern (port 1883), men alla klienter kan inte använda det
  (Qt 5.6 på Sailfish saknar QtMqtt).
- Relaterat, redan driftsatt i 2.1.11/2.1.12: inaktiva HTTP-klienter kastas efter
  `server.client_inactive_timeout` (15 min) och får en engångs-resubscribe vid
  nästa PICKUP om de återkommer inom 24 timmar utan att först prenumerera om.

## Mål

- PICKUP med valfri parameter `wait` (sekunder). Är kön tom väntar servern tills
  ett meddelande kommer eller tiden går ut, och svarar sedan.
- Lägre latens och färre förfrågningar för klienter som väljer det.
- **Oförändrat protokoll och direkt svar** för klienter som inte skickar `wait`.
- Lätt att stänga av (inställning) och backa (sparad binär).

## Icke-mål (i första steget)

- Kvittens/omleverans av meddelanden som tappas när anslutningen dör mitt i ett svar.
  Behåll dagens leveranssemantik för en pilot med okritiska meddelanden.
  Beslut (Mikael 2026-12-23): long-poll får användas även av klienter som tar
  emot `/alarm`, t.ex. Jollan. Följ upp tappade meddelanden under piloten.
- SSE/WebSocket.

## Steg 1: Servern (Moustique)

1. **Protokoll**
   - `PICKUP` får den valfria parametern `wait` (heltal sekunder, base64 som övriga
     fält).
   - Saknas `wait` eller är den 0 är beteendet exakt som i dag.
   - Tillåt icke-negativa heltal i sekunder. Avvisa ogiltiga värden och
     talspill före köåtkomst. Begränsa sekunderna till serverns tak innan
     omvandling till `time.Duration`.
   - Svarsformatet är oförändrat: `sendJSON` med `{}` vid tom timeout.
     En normal timeout är ett lyckat HTTP-svar, inte ett anslutningsfel.
2. **Konfiguration**
   - Förslag för piloten: `server.long_poll_max_wait` (hela sekunder som
     duration), saknad eller `0` = av, `25s` = rekommenderat tak vid aktivering.
     Då kan konfigurationsladdaren inte förväxla explicit noll med standardvärdet.
     Vid avstängning ignoreras `wait`. Räkna med omstart vid YAML-ändring;
     nodbrytaren nedan är den snabba vägen tillbaka utan serveromstart.
3. **Implementation**
   - `handleConnection` sätter i dag `conn.SetDeadline(now + server.timeout)`
     (5s på rostock, `server.go:805`).
   - Först efter autentisering och validering i `handlePickup`: ge just detta
     anrop en deadline på effektiv väntetid plus skrivmarginal (t.ex. 25 + 5 s).
     Behåll ordinarie gräns för inläsning. Avbryt före köuttag om deadline
     inte kan sättas. Väntan styrs av separat timer, inte av skrivtimeout.
   - Under `b.mu`: ersätt eventuell äldre väntare för samma broker och
     klientnamn, kontrollera vanliga **och** levererbara systemmeddelanden
     och leverera direkt om något finns. Annars registrera väntaren innan
     låset släpps. Vänta aldrig med låset taget. Räkna varje anrop bara en gång.
   - Gör inte en provhämtning med `Pickup` eller `getSystemMessages`:
     de ändrar köer och markörer. `LatestSystemPickup` jämför hela sekunder
     med `>`; en publicering samma sekund kan missas. Använd ett stigande
     internt sekvensnummer per broker och en markör per klient för systemkön,
     även vid SUBSCRIBE. Behåll tidsstämplar för visning och utgångstid.
   - Signalera utan att blockera efter köinsättning i `deliverLocked` och
     till berörda väntare i `PublishSystemMessage`. Ingen ändring i MQTT-push.
   - Även en vanlig PICKUP ersätter äldre väntan. När signal, timer eller
     avbrott inträffar: ta låset igen och kontrollera väntarens identitet.
     Bara aktuell väntare får ta bort sig och tömma kön. Ersatt anrop ger
     `{}` utan att röra efterträdaren, kön eller markörerna. Vid timeout gör
     aktuell väntare en sista kökontroll under låset. Senare publiceringar
     ligger kvar till nästa anrop. Vid känt avbrott: städa utan köuttag.
   - En väntande klient räknas som aktiv:
     - Uppdatera `LatestPickup` både vid start och slut av väntan.
     - Låt `kickInactiveClients` hoppa över klienter med en aktiv väntare.
   - Okänd klient med `wait`: kör dagens direktväg, inklusive systemkön och
     engångs-resubscribe efter utkastning. Returnera inte ovillkorligt `{}`.
   - Avbryt väntan vid serverstopp (ctx) och om anslutningen stängs. Det är svårt
     med rå `net.Conn`; åtminstone vid timeout och ctx.
   - Begränsa antalet väntare både per broker och totalt, väl under
     `Server.Start`:s hårdkodade `maxConnections := 1000` (`server.go:747`) och
     tillgängliga filbeskrivare så att väntande PICKUP aldrig svälter ut
     `POST`/`GETVAL`/`SUBSCRIBE` med `503`. Vid fullt: vanlig PICKUP.
     Frigör platser på alla utvägar.
   - Kontrollera skrivfelet från svaret efter en long-poll (`sendJSON` ignorerar det
     i dag). Logga klientnamn och antal förlorade meddelanden, och räkna dem i
     `STATS` (t.ex. `long_poll_write_errors`, `long_poll_lost_messages`) så att
     SceneryGo:s övervakning kan läsa dem.
   - Räkna inte in long-poll-väntetiden i `broker.serveTime` (`server.go:1235`),
     annars skjuter `average_request_time` i `STATS`/web-admin i höjden till
     flera sekunder när få anrop väntar upp till 25 s.
4. **Tester**
   - Utan `wait`: direkt svar.
   - Synkronisera tester med registrerad väntare, inte korta `sleep`.
     Testa redan köat, publicering under väntan, systemmeddelande samma
     sekund, utkastad klient, tom timeout och publicering vid timeoutgränsen.
   - Kör `go test -race .` med samtidig publicering, ersättning och avbrott.
     Verifiera att ingen gammal väntare tömmer kön eller raderar en ny,
     att meddelandet finns i exakt ett svar eller kvar i kön och att inga
     väntare läcker vid stopp, frånkoppling eller fullt tak.
   - Klienten kastas inte medan den väntar.
   - Prova saknad, nollställd, ogiltig och för stor väntetid. Testa över
     verklig HTTP-anslutning med kortare ordinarie deadline än väntetiden
     och en parallell vanlig klient som fortsätter polla varje sekund.
5. **Driftsättning**
   - Först efter godkännande. En ny version (bump `main.go`).
   - Backup av binären (`moustique.bak-<ver>`) och `make deploy-rostock`.
   - Funktionen är av som standard: lägg till `long_poll_max_wait: 25s` under
     `server:` i `/etc/moustique/config.yaml` (backup först) och starta om.
     Driftsätt gärna binären först med funktionen av och verifiera att vanliga
     klienter fungerar, slå sedan på den.
   - Använd ett separat klientnamn och testtopic
     genom nginx. Kontrollera både tom väntan längre än 5 s och att ett
     meddelande väcker klienten. Använd aldrig en driftklients namn:
     testanropet skulle kunna tömma dess kö.

## Steg 2: SceneryGo

- **Profil:** `moustique.long_poll_wait: 25s` per nod. 0 eller saknad = dagens
  polling.
- **Brytare medan noden kör:** `/mushroom/setting/LONG_POLL_<NOD>`
  - Föreslagen prioritet: MQTT eller profil utan positiv väntetid ⇒ aldrig
    long-poll. Annars krävs `1` för att aktivera profilens väntetid.
    `0` eller saknat värde ⇒ vanlig polling. Logga ogiltiga värden och
    läsfel, välj vanlig polling tills en giltig inställning hämtats.
  - Läs vid start och uppdatera en lokal kopia med högst ett GETVAL per
    minut, oberoende av polltakten. Inte ett extra GETVAL per PICKUP.
    Använd kopian vid nästa anrop. Visa fördröjningen i HOUSE_DASHBOARD:
    upp till en minut för läsning plus återstående anropstid vid normalt nät.
- **Var koden finns:** MESSAGE_POLLER (`services/service.go`) och Sitoor använder
  Moustiques Go-klientbibliotek `github.com/moustiqueserver/moustique/clients/go/moustique`
  (i Moustique-repot, `clients/go/moustique/client.go`), inte `SceneryGo/pkg/moustique`.
  Long-poll-stödet läggs i biblioteket (opt-in, oförändrat för andra användare),
  pushas, och SceneryGo:s `go.mod` uppdateras till den nya versionen.
- **HTTP-timeout:** `clients/go/moustique/client.go` har i dag
  `http.Client{Timeout: 10s}`. PICKUP med wait behöver en egen klient/timeout
  `wait + 10s`. Återanvänd befintlig transport och TLS-inställningar.
  Knyt anropet till tjänstens context så stopp avbryter väntan direkt.
- **En pollare per klient:** `services/sitoor/service.go:setupChat` gör
  egen PICKUP var 2 s på delad klient. Den skulle avbryta MESSAGE_POLLER.
  Låt en gemensam ägare sköta hämtningen i long-poll-läge; behåll Sitoors
  reservloop när MESSAGE_POLLER saknas. Testa båda fallen och lägesbyte.
  Konkret: Sitoor hoppar över sin egen PICKUP när MESSAGE_POLLER körs på noden
  och fortsätter som i dag annars. Det är en ändring på några rader.
- **Watchdog:** `services/builtin.go:messagePollerService` skickar
  `WATCHDOG=1` först efter `s.Tick()`. `clients/go/moustique/client.go:Pickup`
  kör dessutom `Resubscribe()` synkront vid serversignal, trots att
  periodisk omprenumeration redan körs separat. Samordna alla tre orsaker
  (serversignal, återanslutning, periodisk) via samma `goSingleFlight`.
  Testa långsam omprenumeration och timeout mot faktisk `WatchdogSec`.
  Budgetera även callbacks och backoff. Skicka inte livstecken från en
  fristående timer som kan dölja en fastlåst pollare.
  Konkret: i Go-biblioteket startar `Pickup()` resubscribe i en goroutine, högst
  en åt gången. Ett PICKUP-anrop tar då som mest `wait + HTTP-marginal`
  (25 + 10 s), alltså under `WatchdogSec=60`.
- **Reserv:**
  - Kontrollera HTTP-status, läsfel och avkodning. Dagens `Pickup` kan
    returnera `nil` vid trasig JSON. Skilj fel från ett giltigt tomt svar.
    Vid fel: begränsad backoff med slumpmässig variation, vanlig polling,
    nytt försök med long-poll efter en paus om brytaren fortfarande är på.
  - Äldre server (ignorerar `wait`, svarar direkt) ⇒ fungerar som vanlig polling.
    Behåll minst `poll_interval` mellan anropsstarter även vid snabba
    systemmeddelanden. Efter en full väntan kan nästa anrop börja direkt.
    Testa mot äldre och avstängd server samt upprepad resubscribe.
- Uppdatera versionen i `main.go`. Efter godkännande: börja på en nod
  (derby om dess prenumerationer lämpar sig för piloten). Utvärdera innan
  beziers eller andra noder följer.

## Steg 3: moustique-ntfy-sailfish (Jollan)

- Inställning "Long-poll" i SettingsDialog, **av** som standard, med förklarande
  text.
- **Schemaläggning:** `daemon.cpp:finishCycle` anropar `armNext` först
  efter rundan. En tom väntan på 25 s följd av 300–375 s sömn ger alltså
  325–400 s mellan starter, inte 300 s. Vid köat meddelande avslutas anropet
  direkt och då finns inget extra 25-sekundersfönster.
  - Viloläge: behåll vanlig polling som standard. Experimentera separat
    med ett enda begränsat fönster och dra av förfluten tid från nästa
    väntan för att inte senarelägga nästa hämtning. Ingen omedelbar
    omstart i viloläge. Mät batteri, väckningar och faktisk leveranstid.
  - Vaken/laddar: om kontinuerlig täckning önskas, förnya efter avslutat
    anrop utan extra 10 s lucka. Begränsa snabba svar som i SceneryGo.
    Håll BackgroundActivity igång under rundan, aldrig två anrop per broker.
- **Timeout:** `src/lib/moustiqueclient.cpp` avbryter efter 20 s. Ge bara
  long-poll t.ex. 35 s vid `wait=25`. Behåll marginal till `daemon.cpp`:s
  60 s rundgräns. Testa flera brokers, nätbyte och återgång till vila.
  nginx har `proxy_read_timeout 300s` på port 33335, men det garanterar
  inte att en mobilanslutning överlever.
- Vid fel: vanlig poll som reserv.

## Övervakning: tjänsten LONG_POLL_MONITOR i SceneryGo

Byggs och driftsätts **innan** long-poll slås på någonstans, så att vi har en
mätning av dagens läge att jämföra med.

- **Tjänst i SceneryGo**, `LONG_POLL_MONITOR` med `WithRunAt` för en nod (förslag:
  beziers). Problem raisas och rensas med `pkg/attention` (`Reporter.Raise` och
  `Reporter.Clear`), samma mönster som `topicwatcher` och `sonoffclient`.
- **Nodens egen leverans:**
  - Publicerar ett numrerat meddelande (löpnummer och tidsstämpel) var 30 s till
    `/monitor/longpoll/<nod>` och prenumererar på det via nodens vanliga klient.
    Meddelandena går alltså samma väg som all annan trafik, med long-poll om
    brytaren är på.
  - Upptäcker luckor, dubbletter och fördröjning.
  - Ett meddelande räknas som förlorat först när det är så gammalt att en fördröjd
    leverans är utesluten (t.ex. 2 min).
- **Jollans leverans:**
  - Jollan har en separat mottagare: moustique-mon (`tools/moustique-mon.py`) med en
    ny long-poll-väg som läge.
  - SceneryGo-tjänsten publicerar de numrerade meddelandena till `/monitor/jolla`.
    moustique-mon har redan `publish` för samma sak, så logiken flyttas till tjänsten.
  - Jollan rapporterar senast mottagna löpnummer och antal luckor med PUTVAL till
    `/mushroom/status/<namn>`.
  - Tjänsten jämför det med vad den har publicerat. Telefonen kan sova i upp till
    ~6 min, så toleransen måste vara större än för noden.
- **Serversidan:** tjänsten läser `long_poll_write_errors` och
  `long_poll_lost_messages` från `STATS` en gång per minut och reagerar på ökningar.
- **Problem:**
  - Konstaterad förlust raisar `LONG_POLL_LOSS_<KLIENT>`
    (`<KLIENT>` = nodnamn eller `JOLLA`) med antal, tidpunkter och vilken väg.
  - Ökade skrivfel på servern raisar `LONG_POLL_WRITE_ERRORS`.
  - Uteblivna rapporter från Jollan i över 1 h raisar en Warning, inget Problem,
    eftersom telefonen kan vara avstängd.
  - Beslut (Mikael 2026-12-24): ett Problem står kvar tills det kvitteras, ingen
    automatisk rensning. En förlust är en händelse i det förflutna, så själva
    kvitteringen avslutar Problemet.
    - En kvittering i HOUSE_DASHBOARD döljer bara ett öppet Problem
      (`services/problems`, `acked`). Därför prenumererar tjänsten på
      `/mushroom/problem/<ID>/ack` och anropar `Reporter.Clear(id)` när värdet
      är `1`.
    - Nya förluster efter kvitteringen raisar ett nytt, okvitterat Problem och
      göms inte under den gamla kvitteringen.
    - Förluster medan Problemet är öppet och okvitterat uppdaterar detaljerna
      (antal och senaste tidpunkt) via ny `Raise` med samma ID.
    - En snooze (unix-tid på ack-topicet) avslutar inte Problemet.
- **Batteri på Jollan:** en long-poll-väg i moustique-mon håller telefonen vaken mer.
  Kör den bara under piloten (några dagar) och stäng sedan av den. Själva ntfyd
  påverkas inte av övervakningen.

## Risker och öppna frågor

- **Tappade svar:** även en anslutning som dött under väntan kan se aktiv
  ut när servern tömmer kön. `sendJSON` kontrollerar inte skrivfel.
  Registrera sådana fel, men en lyckad skrivning bevisar inte mottagning.
  Återköa inte blint: klienten kan redan ha hunnit utföra en åtgärd.
  Upptäcks av LONG_POLL_MONITOR (se ovan).
- **Resurser:** en goroutine och en öppen fd per väntande klient. Taket ovan
  begränsar det.
- **Rå `net.Conn`-server:** att upptäcka att klienten stängt under väntan kräver
  läsning på anslutningen. Annars upptäcks det först vid skrivning (svaret går
  förlorat ⇒ samma risk som ovan).
- **Proxy-buffring** (nginx) får inte hålla kvar svaret. `proxy_buffering` bör
  inte påverka ett enda komplett svar, men verifiera.
- **SceneryGo-noder med `use_mqtt: true`** berörs inte.
- **Beslut efter pilot:** jämför samma nod före/efter: HTTP-anrop inklusive
  GETVAL, leveranstid, öppna väntare, ersatta anrop, skrivfel, omprenumerationer
  och watchdog-omstarter. Skilj normal väntetid från leveranstid i
  `events.PickupTick`. Stäng av nodbrytaren vid tappade testmeddelanden,
  upprepade avbrott eller omstarter. Kontrollera att vanlig polling återupptas
  innan fler noder aktiveras. Spara tidigare binär och konfiguration.

## Senare steg (inte i denna plan)

- **Kvittens:**
  - PICKUP returnerar en sekvens/cursor, och nästa PICKUP skickar `ack=<cursor>`.
  - Obekräftade meddelanden levereras om.
  - Klienter avduplicerar på meddelande-id.
- Long-poll för fler klientbibliotek (Python, Perl, Android, JS).
