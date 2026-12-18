// Normal transport regression: backend restart with two requests outstanding.
#include <cassert>
#include <cstring>
#include <future>
#include <iostream>

#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#include "ipc.hpp"

int main(int argc, char** argv) {
    using namespace parlay;
    assert(argc == 2);  // isolated fixture socket path
    int server = ::socket(AF_UNIX, SOCK_STREAM, 0);
    if (server < 0) {
        std::perror("create private Unix-domain socket");
        return 1;
    }
    sockaddr_un addr{};
    addr.sun_family = AF_UNIX;
    assert(std::strlen(argv[1]) < sizeof(addr.sun_path));
    std::strcpy(addr.sun_path, argv[1]);
    if (::bind(server, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) != 0) {
        std::perror("bind private fixture socket");
        return 1;
    }
    assert(::listen(server, 2) == 0);
    auto backend = std::async(std::launch::async, [server] {
        int first = ::accept(server, nullptr, nullptr);
        assert(first >= 0);
        std::string frame;
        assert(uds::readFrame(first, frame) && uds::readFrame(first, frame));
        ::close(first);
        int restarted = ::accept(server, nullptr, nullptr);
        assert(restarted >= 0 && uds::readFrame(restarted, frame));
        auto id = Json::parse(frame).find("request_id")->asInt();
        auto response = Json::objectOf({{"type", Json("response")},
                                       {"request_id", Json(id)},
                                       {"ok", Json(true)}});
        assert(uds::writeFrame(restarted, response.dump()));
        ::close(restarted);
    });
    Config cfg = Config::defaults();
    IpcClient client(cfg, argv[1]);
    auto ping = [&] { return client.post("ping", {}); };
    auto a = std::async(std::launch::async, ping);
    auto b = std::async(std::launch::async, ping);
    assert(!a.get().ok && !b.get().ok);
    assert(ping().ok);
    backend.get();
    client.stop();
    ::close(server);
    ::unlink(argv[1]);
    std::cout << "IPC restart and multi-request drain passed\n";
}
