// einsora-vz runs one VM with Apple's Virtualization framework, which only Swift and Objective-C can
// call (ADR-0047). It decides nothing: the driver in the einsora binary starts it, in a sandbox, and gives
// it the VM on standard input; the VM's supervisor, a process of its own, carries the guest's network.
//
//   einsora-vz check   says whether this Mac can run VMs: exit status 0, or a reason on standard error
//   einsora-vz run     runs the VM described by the first line of standard input, as JSON
//
// While it runs, each further line "stop" asks the guest to shut down, and the end of standard input
// turns the VM off: it never outlives the supervisor, which holds the other end. File descriptor 3 is the guest's network, a datagram
// socket with one Ethernet frame each, and 4 is for connections to the guest's vsock ports: a datagram
// with a number and a port asks for one, and the answer has that number and the connection's file
// descriptor. The same number with port 0 then says it has arrived.
// Standard output says "started", then "stopped" if the guest shut down by itself. Exit status 0 means
// the VM ended in order, 1 that it didn't, with the reason on standard error.
import Foundation
import Virtualization

struct Config: Decodable {
    var cpus: Int
    var memoryMiB: UInt64
    var disk: String  // a raw image, written to
    var seed: String  // an ISO image, read only
    var variables: String  // the EFI variables, made if missing
    var mac: String
}

let networkFD: Int32 = 3
let connectFD: Int32 = 4

func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data((message + "\n").utf8))
    exit(1)
}

func say(_ line: String) {
    FileHandle.standardOutput.write(Data((line + "\n").utf8))
}

func makeConfiguration(_ c: Config) throws -> VZVirtualMachineConfiguration {
    let vm = VZVirtualMachineConfiguration()
    vm.platform = VZGenericPlatformConfiguration()
    vm.cpuCount = c.cpus
    vm.memorySize = c.memoryMiB << 20

    let variables = URL(fileURLWithPath: c.variables)
    let boot = VZEFIBootLoader()
    boot.variableStore =
        FileManager.default.fileExists(atPath: c.variables)
        ? VZEFIVariableStore(url: variables)
        : try VZEFIVariableStore(creatingVariableStoreAt: variables)
    vm.bootLoader = boot

    // Cached, since Linux guests' file systems have been damaged with the automatic mode, and each
    // flush the guest asks for reaches the disk.
    let disk = try VZDiskImageStorageDeviceAttachment(
        url: URL(fileURLWithPath: c.disk), readOnly: false, cachingMode: .cached, synchronizationMode: .fsync)
    let seed = try VZDiskImageStorageDeviceAttachment(url: URL(fileURLWithPath: c.seed), readOnly: true)
    vm.storageDevices = [
        VZVirtioBlockDeviceConfiguration(attachment: disk),
        VZVirtioBlockDeviceConfiguration(attachment: seed),
    ]

    guard let mac = VZMACAddress(string: c.mac) else { fail("not an Ethernet address: \(c.mac)") }
    let network = VZVirtioNetworkDeviceConfiguration()
    network.macAddress = mac
    network.attachment = VZFileHandleNetworkDeviceAttachment(
        fileHandle: FileHandle(fileDescriptor: networkFD, closeOnDealloc: false))
    vm.networkDevices = [network]

    vm.socketDevices = [VZVirtioSocketDeviceConfiguration()]
    vm.entropyDevices = [VZVirtioEntropyDeviceConfiguration()]
    // Nothing else: no graphics, sound, USB, clipboard, shared folders, or nested virtualization.
    try vm.validate()
    return vm
}

/// Sends an answer to a request for a connection: the request's own number, and the connection if there
/// is one. A file descriptor travels as control data, which Swift has no names for: a header of its
/// length, level, and type, then the descriptor. It reports whether the answer was sent.
@discardableResult
func answer(_ request: UInt32, _ connection: Int32?) -> Bool {
    var id = request
    return withUnsafeMutableBytes(of: &id) { body in
        var part = iovec(iov_base: body.baseAddress, iov_len: body.count)
        var control: (UInt32, Int32, Int32, Int32) = (16, SOL_SOCKET, SCM_RIGHTS, connection ?? -1)
        return withUnsafeMutablePointer(to: &part) { parts in
            withUnsafeMutableBytes(of: &control) { rights in
                var message = msghdr()
                message.msg_iov = parts
                message.msg_iovlen = 1
                if connection != nil {
                    message.msg_control = rights.baseAddress
                    message.msg_controllen = socklen_t(rights.count)
                }
                return sendmsg(connectFD, &message, 0) >= 0
            }
        }
    }
}

final class Machine: NSObject, VZVirtualMachineDelegate {
    let vm: VZVirtualMachine
    /// Connections sent but not yet received. macOS now and then breaks a socket on its way to another
    /// process if its sender has closed it already, so they're kept until the supervisor has them.
    var sent: [UInt32: VZVirtioSocketConnection] = [:]

    init(_ configuration: VZVirtualMachineConfiguration) {
        vm = VZVirtualMachine(configuration: configuration)  // on the main queue
        super.init()
        vm.delegate = self
    }

    func start() {
        vm.start { result in
            if case .failure(let error) = result { fail("couldn't start the VM: \(error.localizedDescription)") }
            say("started")
        }
    }

    func guestDidStop(_: VZVirtualMachine) {
        say("stopped")
        exit(0)
    }

    func virtualMachine(_: VZVirtualMachine, didStopWithError error: Error) {
        fail("the VM stopped: \(error.localizedDescription)")
    }

    func virtualMachine(
        _: VZVirtualMachine, networkDevice _: VZNetworkDevice, attachmentWasDisconnectedWithError error: Error
    ) {
        fail("the VM lost its network: \(error.localizedDescription)")
    }

    /// Connects to the guest's port and answers with the connection.
    func connect(_ request: UInt32, port: UInt32) {
        guard vm.state == .running, let device = vm.socketDevices.first as? VZVirtioSocketDevice else {
            answer(request, nil)
            return
        }
        device.connect(toPort: port) { result in
            guard case .success(let connection) = result else {
                answer(request, nil)
                return
            }
            if answer(request, connection.fileDescriptor) {  // sending it makes a copy
                self.sent[request] = connection
            } else {
                connection.close()
            }
        }
    }

    /// Closes this process's copy of a connection the supervisor has.
    func received(_ request: UInt32) {
        sent.removeValue(forKey: request)?.close()
    }
}

func run() -> Never {
    // Its supervisor decides when it stops: a signal to their whole process group must not end the VM
    // before the guest has shut down.
    for sig in [SIGTERM, SIGINT, SIGHUP, SIGPIPE] { signal(sig, SIG_IGN) }
    guard let line = readLine(), let config = try? JSONDecoder().decode(Config.self, from: Data(line.utf8)) else {
        fail("no VM on standard input")
    }
    let machine: Machine
    do { machine = Machine(try makeConfiguration(config)) } catch { fail(error.localizedDescription) }
    machine.start()

    Thread.detachNewThread {
        while let line = readLine() {
            guard line == "stop" else { continue }
            DispatchQueue.main.async { if machine.vm.canRequestStop { try? machine.vm.requestStop() } }
        }
        exit(1)  // its supervisor is gone, and the VM goes with this process
    }
    Thread.detachNewThread {
        var words: (UInt32, UInt32) = (0, 0)  // the request's number, and the port
        while true {
            let size = withUnsafeMutableBytes(of: &words) { recv(connectFD, $0.baseAddress, $0.count, 0) }
            if size < 0 && errno == EINTR { continue }
            guard size > 0 else { return }
            guard size == 8 else { continue }
            let (request, port) = words
            DispatchQueue.main.async {
                if port == 0 { machine.received(request) } else { machine.connect(request, port: port) }
            }
        }
    }
    dispatchMain()
}

switch CommandLine.arguments.dropFirst().first {
case "check":
    if !VZVirtualMachine.isSupported { fail("this Mac can't run VMs") }
case "run":
    run()
default:
    fail("einsora-vz is part of einsora, which runs it")
}
