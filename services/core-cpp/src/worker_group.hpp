// Owned short-lived workers. Reap completed threads before starting a new one,
// then stop accepting and join the remainder before destroying captured state.
#pragma once

#include <atomic>
#include <exception>
#include <functional>
#include <iostream>
#include <list>
#include <memory>
#include <mutex>
#include <thread>
#include <utility>

namespace parlay {

class WorkerGroup {
public:
    ~WorkerGroup() { stop(); }
    bool launch(std::function<void()> fn) {
        std::lock_guard<std::mutex> lock(mu_);
        if (stopped_) return false;
        for (auto it = threads_.begin(); it != threads_.end();) {
            if (it->done->load()) {
                it->thread.join();
                it = threads_.erase(it);
            } else {
                ++it;
            }
        }
        auto& worker = threads_.emplace_back();
        try {
            worker.done = std::make_shared<std::atomic<bool>>(false);
            worker.thread = std::thread([done = worker.done, fn = std::move(fn)] {
                try {
                    fn();
                } catch (...) {
                    std::cerr << "[core] background worker failed\n";
                }
                done->store(true);
            });
        } catch (...) {
            threads_.pop_back();
            throw;
        }
        return true;
    }
    void reopen() {
        std::lock_guard<std::mutex> lock(mu_);
        stopped_ = false;
    }
    void stop() {
        std::list<Worker> active;
        {
            std::lock_guard<std::mutex> lock(mu_);
            stopped_ = true;
            active.swap(threads_);
        }
        for (auto& worker : active) worker.thread.join();
    }
private:
    struct Worker {
        std::shared_ptr<std::atomic<bool>> done;
        std::thread thread;
    };
    std::mutex mu_;
    std::list<Worker> threads_;
    bool stopped_ = false;
};

}  // namespace parlay
