// Exemplo didático de io_uring em Go usando github.com/pawelgaczynski/giouring.
//
// ============================================================================
// O QUE É io_uring (versão curta)
// ============================================================================
//
// No modelo "clássico" (epoll, que é o que o runtime do Go usa por baixo do
// net.Conn), o fluxo é:
//
//	1. pergunto ao kernel "esse socket está pronto pra ler?"  (epoll_wait)
//	2. kernel responde "sim"
//	3. eu faço a syscall read()/recv() de fato              (mais uma syscall)
//
// Ou seja: o kernel avisa que dá pra fazer, mas quem faz é você, e cada
// operação custa pelo menos uma syscall (troca user space <-> kernel space).
//
// No io_uring o modelo é "faça isso pra mim e me avise quando terminar":
//
//	1. eu escrevo um pedido ("recv no fd 7, nesse buffer") numa fila
//	2. o kernel executa o pedido sozinho
//	3. o kernel escreve o resultado ("li 25 bytes") em outra fila
//
// Essas duas filas são "anéis" (ring buffers) em memória COMPARTILHADA entre
// o seu processo e o kernel (mmap). Por isso o nome: io_uring = "io userspace ring".
//
//	                 seu processo (user space)
//	   ┌──────────────────────────────────────────────────┐
//	   │  SQ  (Submission Queue) -> você escreve pedidos │  SQE = Submission Queue Entry
//	   │  CQ  (Completion Queue) <- você lê resultados   │  CQE = Completion Queue Event
//	   └──────────────────────────────────────────────────┘
//	                      ▲ memória compartilhada ▼
//	                       kernel (kernel space)
//
// Como as filas são memória compartilhada, dá pra enfileirar 100 pedidos e
// entregar todos com UMA única syscall (io_uring_enter). E dá pra colher 100
// resultados sem syscall nenhuma, só lendo a CQ. Menos syscalls = menos troca
// de contexto = mais requisições por segundo. É daí que vem a vantagem dos
// frameworks no topo do http-arena.
//
// Cada pedido carrega um campo "user_data" (um uint64 livre). O kernel não
// mexe nele: só copia pro resultado. É assim que você descobre "esse CQE é
// a resposta de QUAL pedido?". Os resultados podem chegar fora de ordem.
//
// ============================================================================
// O DESAFIO EM GO
// ============================================================================
//
// Um ring NÃO é thread-safe: duas goroutines escrevendo na SQ ao mesmo tempo
// corrompem a fila. A solução clássica (e a que usamos aqui) é:
//
//   - UMA goroutine é dona do ring (o "event loop"). Só ela mexe na SQ/CQ.
//   - As outras goroutines mandam pedidos para o loop por um channel e
//     esperam a resposta em outro channel.
//
//	 goroutine conexão A ──┐                         ┌──> kernel executa
//	 goroutine conexão B ──┼─> chan submissions ─> loop ──> SQ
//	 goroutine accept    ──┘        ▲                │
//	                                │                └──< CQ  <── kernel terminou
//	            reply chan <────────┴── loop entrega o resultado pra quem pediu
//
// Isso deixa a API "bloqueante" e confortável (n, err := u.Recv(fd, buf)),
// igual a net.Conn, mas por baixo é io_uring.
//
// AVISO HONESTO: essa ponte com channels custa caro (trocas de goroutine,
// alocações). Frameworks como o ioxide não fazem isso: eles têm um loop por
// núcleo de CPU e escrevem o código da aplicação como máquina de estados
// dentro do próprio loop, sem channels. Aqui o objetivo é ENTENDER, não
// ganhar benchmark.
//
// Requisitos: Linux >= 5.19 recomendado (o exemplo usa accept/recv/send/close
// via io_uring). Se der EPERM ao criar o ring, veja o sysctl
// kernel.io_uring_disabled (algumas distros/containers desabilitam io_uring).
//
// Rodar:  go run -ldflags=-checklinkname=0 ./iouring
//
// Por que a flag? O giouring usa //go:linkname para chamar syscall.mmap e
// syscall.munmap (funções internas do pacote syscall). Desde o Go 1.23 o
// linker bloqueia linkname para símbolos internos que não foram
// "liberados"; -checklinkname=0 desliga essa checagem. A lib é de 2023 e
// não foi atualizada para isso.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"github.com/pawelgaczynski/giouring"
	"golang.org/x/sys/unix"
)

const (
	addr = "127.0.0.1:9000"

	// Quantas entradas cabem na SQ. O kernel arredonda para potência de 2
	// e a CQ fica, por padrão, com o dobro desse tamanho.
	ringEntries = 256

	// user_data reservado para o "despertador" do loop (ver eventfd abaixo).
	// Pedidos de verdade usam IDs a partir de 1.
	wakeupID uint64 = 0
)

// ============================================================================
// Tipos que trafegam entre as goroutines e o event loop
// ============================================================================

// opKind diz qual operação de I/O queremos que o kernel execute.
type opKind int

const (
	opAccept opKind = iota // aceitar conexão nova num socket que está em listen
	opRecv                 // ler bytes de um socket
	opSend                 // escrever bytes num socket
	opClose                // fechar um fd
)

func (k opKind) String() string {
	return [...]string{"accept", "recv", "send", "close"}[k]
}

// request é o "pedido" que uma goroutine qualquer manda para o loop.
// O loop transforma isso em um SQE.
type request struct {
	kind opKind
	fd   int
	// buf é a memória onde o kernel vai ler (send) ou escrever (recv).
	// IMPORTANTE: o kernel guarda só o ENDEREÇO desse buffer. Enquanto a
	// operação não terminar, esse slice precisa continuar vivo, senão o GC
	// pode liberar a memória e o kernel escreveria em lixo. Por isso o loop
	// guarda o *request inteiro no mapa `pending` até o CQE chegar.
	buf []byte
	// reply é por onde o loop devolve o resultado. Buffer de 1 para o loop
	// nunca ficar travado esperando quem pediu.
	reply chan result
}

// result é o que o kernel respondeu, já traduzido para Go.
type result struct {
	// n é o campo `res` do CQE quando >= 0. O significado depende da operação:
	//   accept -> fd da nova conexão
	//   recv   -> quantos bytes foram lidos (0 = o outro lado fechou)
	//   send   -> quantos bytes foram enviados
	//   close  -> 0
	n   int
	err error
}

var errClosed = errors.New("uring: fechado")

// ============================================================================
// Uring: o dono do ring + o event loop
// ============================================================================

type Uring struct {
	ring *giouring.Ring

	// submissions é a "caixa de entrada" do loop. Qualquer goroutine pode
	// escrever aqui; só o loop lê.
	submissions chan *request

	// pending guarda os pedidos que já foram para o kernel e ainda não
	// voltaram. Chave = user_data que colocamos no SQE.
	// Só o loop acessa esse mapa, então não precisa de mutex.
	pending map[uint64]*request
	nextID  uint64

	// --- despertador ---
	// Problema: o loop passa a maior parte do tempo DORMINDO dentro do
	// kernel (io_uring_enter esperando algum CQE). Se uma goroutine mandar
	// um pedido novo pelo channel, o loop não vai ver, porque está preso
	// no kernel, e não num `select`.
	//
	// Solução: um eventfd. É um fd que funciona como um contador: write()
	// soma, read() lê e zera. Deixamos SEMPRE um "read no eventfd"
	// pendente dentro do io_uring. Quando alguém quer acordar o loop, faz
	// write() no eventfd -> o read pendente completa -> aparece um CQE ->
	// io_uring_enter retorna -> o loop acorda e esvazia o channel.
	eventfd    int
	eventfdBuf [8]byte // onde o kernel escreve o valor lido do eventfd

	closing chan struct{} // fechado quando alguém chama Shutdown
	done    chan struct{} // fechado quando o loop terminou de fato
}

// NewUring cria o ring e inicia o event loop numa goroutine própria.
func NewUring() (*Uring, error) {
	// CreateRing faz a syscall io_uring_setup e depois o mmap das filas
	// SQ/CQ para dentro do nosso processo. A partir daqui SQ e CQ são
	// "só memória" que compartilhamos com o kernel.
	ring, err := giouring.CreateRing(ringEntries)
	if err != nil {
		return nil, fmt.Errorf("io_uring_setup: %w", err)
	}

	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		ring.QueueExit()
		return nil, fmt.Errorf("eventfd: %w", err)
	}

	u := &Uring{
		ring:        ring,
		submissions: make(chan *request, 1024),
		pending:     make(map[uint64]*request),
		eventfd:     efd,
		closing:     make(chan struct{}),
		done:        make(chan struct{}),
	}
	go u.loop()
	return u, nil
}

// ---------------------------------------------------------------------------
// Lado das goroutines "clientes" do ring (qualquer goroutine pode chamar)
// ---------------------------------------------------------------------------

// do manda um pedido para o loop e BLOQUEIA a goroutine atual até o kernel
// responder. Bloquear uma goroutine é barato em Go; quem não pode bloquear
// é o loop.
func (u *Uring) do(r *request) (int, error) {
	r.reply = make(chan result, 1)

	// 1) entrega o pedido na caixa de entrada do loop
	select {
	case u.submissions <- r:
	case <-u.done:
		return 0, errClosed
	}

	// 2) acorda o loop (ele pode estar dormindo dentro do kernel)
	u.wakeup()

	// 3) espera a resposta
	select {
	case res := <-r.reply:
		return res.n, res.err
	case <-u.done:
		return 0, errClosed
	}
}

// wakeup soma 1 no contador do eventfd. Isso completa o "read no eventfd"
// que o loop deixou pendente no ring, gerando um CQE que acorda o loop.
func (u *Uring) wakeup() {
	var one [8]byte
	binary.NativeEndian.PutUint64(one[:], 1)
	_, _ = unix.Write(u.eventfd, one[:])
}

// API bonitinha, no estilo net.Conn, em cima do `do`.

func (u *Uring) Accept(listenFd int) (int, error) {
	return u.do(&request{kind: opAccept, fd: listenFd})
}

func (u *Uring) Recv(fd int, buf []byte) (int, error) {
	return u.do(&request{kind: opRecv, fd: fd, buf: buf})
}

func (u *Uring) Send(fd int, buf []byte) (int, error) {
	return u.do(&request{kind: opSend, fd: fd, buf: buf})
}

func (u *Uring) Close(fd int) error {
	_, err := u.do(&request{kind: opClose, fd: fd})
	return err
}

// Shutdown pede para o loop parar e espera ele terminar.
func (u *Uring) Shutdown() {
	close(u.closing)
	u.wakeup()
	<-u.done
}

// ---------------------------------------------------------------------------
// Lado do event loop (só UMA goroutine executa isso)
// ---------------------------------------------------------------------------

func (u *Uring) loop() {
	// Prende essa goroutine numa thread do SO. Não é obrigatório no modo
	// padrão do io_uring, mas alguns modos (ex: IORING_SETUP_SINGLE_ISSUER,
	// DEFER_TASKRUN, muito usados em servidores rápidos) exigem que a mesma
	// thread que criou o ring seja a que submete. Fica de boa prática.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	defer close(u.done)
	defer u.cleanup()

	// Deixa o despertador armado antes de qualquer coisa.
	u.armWakeup()

	for {
		// PASSO 1: pega tudo que as goroutines pediram e escreve na SQ.
		// Repare: isso NÃO é syscall, é só escrever em memória.
		u.drainSubmissions()

		// PASSO 2: io_uring_enter. UMA syscall que faz duas coisas:
		//   - avisa o kernel "tem N SQEs novos, pode executar"
		//   - dorme até existir pelo menos 1 CQE pronto (waitNr = 1)
		// Se já tiver CQE pronto, nem dorme.
		_, err := u.ring.SubmitAndWait(1)
		if err != nil {
			// EINTR: a syscall foi interrompida por um sinal. Isso é
			// NORMAL em Go: o runtime manda SIGURG pras threads para
			// fazer preempção de goroutines. Só tentar de novo.
			if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
				continue
			}
			log.Printf("[ring] io_uring_enter falhou: %v", err)
			return
		}

		// PASSO 3: colhe TODOS os CQEs disponíveis. De novo: sem syscall,
		// só lendo memória compartilhada.
		var seen uint32
		u.ring.ForEachCQE(func(cqe *giouring.CompletionQueueEvent) {
			u.complete(cqe.UserData, cqe.Res)
			seen++
		})
		// Avança o "head" da CQ: diz ao kernel "já li esses N, pode
		// reaproveitar os slots". Se esquecer isso a CQ enche e o kernel
		// para de entregar resultados.
		u.ring.CQAdvance(seen)

		// Alguém pediu para parar?
		select {
		case <-u.closing:
			return
		default:
		}
	}
}

// drainSubmissions esvazia o channel sem bloquear, transformando cada
// request em um SQE.
func (u *Uring) drainSubmissions() {
	for {
		select {
		case r := <-u.submissions:
			u.prepare(r)
		default:
			return
		}
	}
}

// getSQE pega um slot livre na SQ. Se a fila estiver cheia, submete o que
// já tem (liberando espaço) e tenta de novo.
func (u *Uring) getSQE() *giouring.SubmissionQueueEntry {
	for {
		if sqe := u.ring.GetSQE(); sqe != nil {
			return sqe
		}
		_, _ = u.ring.Submit()
	}
}

// prepare traduz um request em um SQE.
func (u *Uring) prepare(r *request) {
	sqe := u.getSQE()

	// Cada Prepare* preenche o SQE com o opcode e os argumentos, quase igual
	// à syscall equivalente. A diferença: em vez de executar agora, só
	// descrevemos o que queremos.
	switch r.kind {
	case opAccept:
		// addr=0/addrLen=0: não queremos saber o endereço do cliente.
		sqe.PrepareAccept(r.fd, 0, 0, 0)
	case opRecv:
		// Passamos o ENDEREÇO do buffer. O kernel vai escrever direto nele
		// quando chegarem dados. (por isso o buffer não pode morrer antes)
		sqe.PrepareRecv(r.fd, bufPtr(r.buf), uint32(len(r.buf)), 0)
	case opSend:
		sqe.PrepareSend(r.fd, bufPtr(r.buf), uint32(len(r.buf)), 0)
	case opClose:
		sqe.PrepareClose(r.fd)
	}

	// Carimba o pedido com um ID. Esse número volta intacto no CQE.
	// Poderíamos usar SetData(unsafe.Pointer(r)), mas guardar ponteiro Go
	// como inteiro esconde ele do GC (que poderia coletar o objeto). Um ID
	// + mapa é o jeito seguro.
	u.nextID++
	id := u.nextID
	sqe.SetData64(id)
	u.pending[id] = r

	log.Printf("[ring] SQE  id=%-3d op=%-6s fd=%d", id, r.kind, r.fd)
}

// complete é chamado para cada CQE: acha quem pediu e entrega o resultado.
func (u *Uring) complete(id uint64, res int32) {
	if id == wakeupID {
		// Foi o despertador. Não tem ninguém esperando por ele; só
		// rearmamos para a próxima vez. Os pedidos novos serão lidos no
		// drainSubmissions da próxima volta do loop.
		u.armWakeup()
		return
	}

	r, ok := u.pending[id]
	if !ok {
		return
	}
	delete(u.pending, id) // a partir daqui o kernel não usa mais r.buf

	log.Printf("[ring] CQE  id=%-3d op=%-6s fd=%d res=%d", id, r.kind, r.fd, res)

	// Convenção do io_uring (igual ao kernel em geral): res negativo é
	// -errno. Ex: res = -104 -> ECONNRESET.
	if res < 0 {
		r.reply <- result{err: syscall.Errno(-res)}
		return
	}
	r.reply <- result{n: int(res)}
}

// armWakeup coloca um "read de 8 bytes no eventfd" na SQ. Ele só completa
// quando alguém chamar wakeup().
func (u *Uring) armWakeup() {
	sqe := u.getSQE()
	sqe.PrepareRead(u.eventfd, bufPtr(u.eventfdBuf[:]), 8, 0)
	sqe.SetData64(wakeupID)
}

// cleanup roda quando o loop termina: avisa quem ainda estava esperando e
// destrói o ring.
func (u *Uring) cleanup() {
	for id, r := range u.pending {
		r.reply <- result{err: errClosed}
		delete(u.pending, id)
	}
	// QueueExit faz munmap das filas e fecha o fd do ring. O kernel cancela
	// as operações que ainda estavam em andamento.
	u.ring.QueueExit()
	_ = unix.Close(u.eventfd)
}

// bufPtr devolve o endereço do primeiro byte do slice, que é o que o kernel
// espera. (o GC do Go não move objetos no heap, então o endereço é estável
// enquanto o slice estiver vivo.)
func bufPtr(b []byte) uintptr {
	if len(b) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&b[0]))
}

// ============================================================================
// Servidor echo usando o Uring
// ============================================================================

// listenTCP cria o socket "na mão", com syscalls. Não usamos net.Listen
// porque ele registra o fd no netpoller (epoll) do runtime do Go, e aqui a
// ideia é que quem faça o I/O seja o io_uring.
func listenTCP(hostport string) (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	// Permite reusar a porta logo após reiniciar o programa.
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		unix.Close(fd)
		return -1, err
	}
	tcpAddr, err := net.ResolveTCPAddr("tcp4", hostport)
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	sa := &unix.SockaddrInet4{Port: tcpAddr.Port}
	copy(sa.Addr[:], tcpAddr.IP.To4())
	if err := unix.Bind(fd, sa); err != nil {
		unix.Close(fd)
		return -1, err
	}
	if err := unix.Listen(fd, 128); err != nil {
		unix.Close(fd)
		return -1, err
	}
	// Repare: o fd é BLOQUEANTE (não usamos O_NONBLOCK). Tudo bem: quem vai
	// "esperar" é o kernel, dentro do io_uring, não a nossa thread.
	return fd, nil
}

// acceptLoop roda numa goroutine: aceita conexões e cria uma goroutine
// por conexão. Igualzinho a um servidor Go normal, só que o Accept é
// io_uring.
func acceptLoop(u *Uring, listenFd int) {
	for {
		connFd, err := u.Accept(listenFd)
		if err != nil {
			log.Printf("[server] accept parou: %v", err)
			return
		}
		log.Printf("[server] nova conexão fd=%d", connFd)
		go handleConn(u, connFd)
	}
}

// handleConn: lê uma mensagem, devolve "echo: <mensagem>". Repete até o
// cliente fechar.
func handleConn(u *Uring, fd int) {
	defer func() {
		_ = u.Close(fd) // até o close passa pelo io_uring
		log.Printf("[server] conexão fd=%d fechada", fd)
	}()

	buf := make([]byte, 4096)
	for {
		// Essa goroutine "bloqueia" aqui, mas nenhuma thread fica presa
		// num recv(): o pedido está na mão do kernel via io_uring.
		n, err := u.Recv(fd, buf)
		if err != nil {
			log.Printf("[server] recv fd=%d: %v", fd, err)
			return
		}
		if n == 0 {
			return // EOF: cliente fechou
		}

		resp := append([]byte("echo: "), buf[:n]...)

		// send pode enviar menos bytes que o pedido (envio parcial),
		// então repetimos até mandar tudo.
		for len(resp) > 0 {
			sent, err := u.Send(fd, resp)
			if err != nil {
				log.Printf("[server] send fd=%d: %v", fd, err)
				return
			}
			resp = resp[sent:]
		}
	}
}

// ============================================================================
// Clientes: net.Dial normal do Go (epoll por baixo), só pra conversar
// com o servidor io_uring.
// ============================================================================

func runClient(id int, msgs int, wg *sync.WaitGroup) {
	defer wg.Done()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		log.Printf("[client %d] dial: %v", id, err)
		return
	}
	defer conn.Close()

	buf := make([]byte, 4096)
	for i := range msgs {
		msg := fmt.Sprintf("olá do cliente %d, mensagem %d", id, i)
		if _, err := conn.Write([]byte(msg)); err != nil {
			log.Printf("[client %d] write: %v", id, err)
			return
		}
		n, err := conn.Read(buf)
		if err != nil {
			log.Printf("[client %d] read: %v", id, err)
			return
		}
		log.Printf("[client %d] recebeu %q", id, buf[:n])
	}
}

func main() {
	log.SetFlags(log.Lmicroseconds)

	// 1) cria o ring e sobe o event loop
	u, err := NewUring()
	if err != nil {
		log.Fatalf("criando io_uring: %v", err)
	}

	// 2) socket de escuta
	lfd, err := listenTCP(addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("[server] ouvindo em %s (fd=%d)", addr, lfd)

	// 3) goroutine que aceita conexões via io_uring
	go acceptLoop(u, lfd)

	// 4) alguns clientes concorrentes, cada um em sua goroutine
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Add(1)
		go runClient(i, 3, &wg)
	}
	wg.Wait()

	// 5) encerra: para o loop (o accept pendente recebe errClosed) e fecha
	// o socket de escuta.
	log.Printf("[main] clientes terminaram, encerrando")
	u.Shutdown()
	_ = unix.Close(lfd)
}
